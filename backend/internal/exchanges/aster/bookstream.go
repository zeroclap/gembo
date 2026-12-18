package aster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/gorilla/websocket"
)

// The top of book of every contract is read from Aster's aggregate !bookTicker
// stream (issue #243), through a small WebSocket client of our own and not
// CCXT's.
//
// Aster documents the stream as real time and it is: unlike Binance's aggregate
// (5 s a symbol), a measurement of 5 minutes on 2026-12-18 read 582 contracts at
// 4,828 messages a second from one connection, and the three contracts compared
// had the same messages and the same changes as their own <symbol>@bookTicker
// streams. One connection holds all of it, and it was not closed.
//
// CCXT cannot do the same. It has no call for the aggregate stream: WatchBidsAsks
// (and WatchTickers) takes the symbols and subscribes to each one's own stream
// in one request, and Aster's connection takes at most 200 streams (CCXT 4.5.92).
// A connection is a wsfeed session as the CCXT ones are: one that fails, goes
// quiet or stalls is thrown away and a new one opened, never reconnected.
//
// The reader never waits for whoever takes the books. It keeps the newest of each
// contract and the taker drains them (next), because a venue closes a connection
// whose reader falls behind (Binance's does from about 3,000 messages a second).

const (
	// bookStreamURL is Aster's futures stream. The stream is asked for with a
	// SUBSCRIBE request: the same endpoint also takes it in the path.
	bookStreamURL = "wss://fstream.asterdex.com/ws"
	// bookStream is the stream of every contract's best bid and ask.
	bookStream = "!bookTicker"
	// bookConnLifetime is when a connection is replaced. Aster closes one after
	// 24 h, and a close it chose would come as a failure.
	bookConnLifetime = 23 * time.Hour
	// bookDialTimeout bounds the connect and the upgrade.
	bookDialTimeout = 10 * time.Second
	// bookReadLimit bounds a frame; a book ticker is about 150 bytes.
	bookReadLimit = 64 << 10
)

// errBookAge says that a connection was replaced for its age.
var errBookAge = errors.New("connection reached its age limit")

// bookUpdate is the newest book of one contract that a connection read.
type bookUpdate struct {
	// book is as CCXT's WatchBidsAsks would give it: the unified symbol, the
	// exchange's time, the best bid and ask and the sizes at them. A size is in
	// base units, as Aster states it.
	book ccxt.Ticker
	// at is when the frame was read, which is when Gembo received the quote.
	at time.Time
}

// bookFrame is what the stream sends: a book ticker (e = "bookTicker"), or the
// answer to a request (id).
type bookFrame struct {
	Event     string `json:"e"`
	UpdateID  int64  `json:"u"`
	Symbol    string `json:"s"`
	Bid       string `json:"b"`
	BidQty    string `json:"B"`
	Ask       string `json:"a"`
	AskQty    string `json:"A"`
	EventTime int64  `json:"E"`
	TxTime    int64  `json:"T"`
	ID        *int64 `json:"id"`
	Code      int    `json:"code"`
	Msg       string `json:"msg"`
	Error     *struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	} `json:"error"`
}

// refusal is what the frame says if it is the venue's refusal of a request.
func (f bookFrame) refusal() (string, bool) {
	switch {
	case f.Error != nil:
		return fmt.Sprintf("code %d: %s", f.Error.Code, f.Error.Msg), true
	case f.Code != 0:
		return fmt.Sprintf("code %d: %s", f.Code, f.Msg), true
	}
	return "", false
}

// parseBook is the book of a bookTicker frame, as ccxt.Ticker states one. raw is
// the frame, kept as the ticker's Info when the caller records it.
func (f bookFrame) parseBook(symbol string, raw []byte, keepRaw bool) (ccxt.Ticker, bool) {
	bid, errBid := strconv.ParseFloat(f.Bid, 64)
	ask, errAsk := strconv.ParseFloat(f.Ask, 64)
	if errBid != nil || errAsk != nil {
		return ccxt.Ticker{}, false
	}
	t := ccxt.Ticker{Symbol: &symbol, Bid: &bid, Ask: &ask}
	// The event time orders the updates (Aster says to order by E). The
	// transaction time is the matching engine's, a few ms before it.
	if ms := f.EventTime; ms > 0 {
		t.Timestamp = &ms
	} else if ms := f.TxTime; ms > 0 {
		t.Timestamp = &ms
	}
	if size, err := strconv.ParseFloat(f.BidQty, 64); err == nil {
		t.BidVolume = &size
	}
	if size, err := strconv.ParseFloat(f.AskQty, 64); err == nil {
		t.AskVolume = &size
	}
	if keepRaw {
		var info map[string]any
		if json.Unmarshal(raw, &info) == nil {
			t.Info = info
		}
		if t.Timestamp != nil {
			datetime := time.UnixMilli(*t.Timestamp).UTC().Format("2006-01-02T15:04:05.000Z")
			t.Datetime = &datetime
		}
	}
	return t, true
}

// order says where a frame stands in its contract's sequence.
type order struct{ eventTime, updateID int64 }

// after reports whether o is later than other: by event time, then update id.
func (o order) after(other order) bool {
	if o.eventTime != other.eventTime {
		return o.eventTime > other.eventTime
	}
	return o.updateID > other.updateID
}

// bookConn is one WebSocket connection to Aster's book stream: the dial, the
// subscription, the reading and the book of each contract it has read. Its life is
// one wsfeed session.
type bookConn struct {
	logger *slog.Logger
	url    string
	// symbols is the unified symbol of each wanted contract, by the id its frames
	// state. A frame of any other contract is counted and dropped.
	symbols map[string]string

	lifetime time.Duration
	keepRaw  bool // keep each frame as its book's Info, for a recording

	ctx    context.Context
	cancel context.CancelCauseFunc
	opened chan struct{} // closed once the socket is open
	done   chan struct{} // closed when the connection is over; err is set by then
	err    error
	wake   chan struct{} // a book is waiting

	mu     sync.Mutex
	latest map[string]bookUpdate // not yet taken
	seen   map[string]order      // the newest frame accepted, kept after it is taken

	messages, conflated, outOfOrder, unknown, malformed, acked atomic.Int64
}

// newBookConn prepares a connection that reads the contracts of ids (the venue's
// id by unified symbol). It dials when started.
func newBookConn(logger *slog.Logger, url string, ids map[string]string) *bookConn {
	symbols := make(map[string]string, len(ids))
	for symbol, id := range ids {
		symbols[id] = symbol
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	return &bookConn{
		logger:   logger,
		url:      url,
		symbols:  symbols,
		lifetime: bookConnLifetime,
		ctx:      ctx,
		cancel:   cancel,
		opened:   make(chan struct{}),
		done:     make(chan struct{}),
		wake:     make(chan struct{}, 1),
		latest:   make(map[string]bookUpdate),
		seen:     make(map[string]order, len(symbols)),
	}
}

// start dials and reads in the background until close or a failure.
func (b *bookConn) start() {
	go func() {
		err := b.serve()
		if err == nil {
			err = errors.New("book connection ended")
		}
		b.err = err
		close(b.done)
		b.logger.Debug("book connection over",
			"contracts", len(b.symbols),
			"messages", b.messages.Load(),
			"conflated", b.conflated.Load(),
			"out_of_order", b.outOfOrder.Load(),
			"unknown", b.unknown.Load(),
			"malformed", b.malformed.Load(),
			"acked", b.acked.Load(),
			"error", err,
		)
	}()
}

// close ends the connection. It does not block.
func (b *bookConn) close() { b.cancel(errors.New("connection closed")) }

// serve dials, subscribes and reads until the connection fails or is closed.
func (b *bookConn) serve() error {
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: bookDialTimeout}
	conn, _, err := dialer.DialContext(b.ctx, b.url, nil)
	if err != nil {
		return fmt.Errorf("dial book stream: %w", err)
	}
	defer func() { _ = conn.Close() }()
	conn.SetReadLimit(bookReadLimit)
	close(b.opened)

	age := time.AfterFunc(b.lifetime, func() { b.cancel(errBookAge) })
	defer age.Stop()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-b.ctx.Done():
			_ = conn.Close() // ends the read below
		case <-stop:
		}
	}()

	request := map[string]any{"method": "SUBSCRIBE", "params": []string{bookStream}, "id": 1}
	if err := conn.WriteJSON(request); err != nil {
		return fmt.Errorf("subscribe to the book stream: %w", err)
	}

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			if cause := context.Cause(b.ctx); cause != nil {
				return cause
			}
			return fmt.Errorf("read book stream: %w", err)
		}
		b.handle(msg, time.Now())
	}
}

// handle takes one frame: a book is kept, a refusal ends the connection, and
// anything else (the answer to a request that was accepted) is ignored.
func (b *bookConn) handle(msg []byte, at time.Time) {
	var f bookFrame
	if err := json.Unmarshal(msg, &f); err != nil {
		b.malformed.Add(1)
		return
	}
	if f.Event != "bookTicker" {
		if reason, refused := f.refusal(); refused {
			b.cancel(fmt.Errorf("aster refused the book stream request: %s", reason))
		} else if f.ID != nil {
			b.acked.Add(1)
		}
		return
	}
	b.messages.Add(1)
	symbol, ok := b.symbols[f.Symbol]
	if !ok {
		b.unknown.Add(1)
		return
	}
	book, ok := f.parseBook(symbol, msg, b.keepRaw)
	if !ok {
		b.malformed.Add(1)
		return
	}
	position := order{eventTime: f.EventTime, updateID: f.UpdateID}
	b.mu.Lock()
	// Frames are not guaranteed to arrive in order in a busy hour: an older one
	// must not replace the newer that was already accepted.
	if last, known := b.seen[symbol]; known && !position.after(last) {
		b.mu.Unlock()
		b.outOfOrder.Add(1)
		return
	}
	b.seen[symbol] = position
	if _, replaced := b.latest[symbol]; replaced {
		b.conflated.Add(1)
	}
	b.latest[symbol] = bookUpdate{book: book, at: at}
	b.mu.Unlock()
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// next blocks until a contract has a book it has not given, and returns the
// newest of each. It is a wsfeed watch: it returns an error once the connection
// is over, which replaces the session.
func (b *bookConn) next() ([]bookUpdate, error) {
	for {
		b.mu.Lock()
		if len(b.latest) > 0 {
			out := make([]bookUpdate, 0, len(b.latest))
			for _, u := range b.latest {
				out = append(out, u)
			}
			clear(b.latest)
			b.mu.Unlock()
			return out, nil
		}
		b.mu.Unlock()
		select {
		case <-b.wake:
		case <-b.done:
			return nil, b.err
		}
	}
}
