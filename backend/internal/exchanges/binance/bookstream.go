package binance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/gorilla/websocket"
)

// The top of book of every contract is read from its own stream,
// <symbol>@bookTicker, and not from the aggregate !bookTicker (issue #267).
// Binance sends each symbol on the aggregate at most once every 5 s (change log
// 2023-12-12); the per-symbol streams are real time. So every quote the
// aggregate gave was up to 5 s behind the market, whatever the collector and the
// worker did with it afterwards.
//
// The per-symbol streams carry about 4,000 messages a second for every USDT
// perpetual together (517 contracts, measured 2026-12-18), and one connection
// falls behind and is closed by Binance beyond roughly 3,000 a second. So the
// contracts are spread over as many connections as keep each under a budget
// (bookBudget), the busy and the quiet ones mixed (planBookShards).
//
// CCXT is not used for them. Its multi-symbol watch leaks goroutines (see
// Client.Tickers), and with one watch per symbol every message would be one of
// CCXT's futures. Each connection is a small client of its own: it dials, asks
// for its streams at the rate Binance allows, and reads. The rules of
// internal/exchanges/base/wsfeed still hold: a connection is a session, and one
// that fails, goes quiet or stalls is thrown away and a new one opened, never
// reconnected in place.

const (
	// bookStreamURL is Binance's routed path for bookTicker. The legacy /ws
	// still serves it, but Binance announced its removal (2026-04-23).
	bookStreamURL = "wss://fstream.binance.com/public/ws"

	bookSuffix = "@bookTicker"

	// bookStreamsPerRequest bounds the streams of one SUBSCRIBE.
	bookStreamsPerRequest = 50
	// bookRequestInterval spaces the SUBSCRIBE requests of a connection: Binance
	// closes a connection that sends more than 10 messages a second, and a
	// request is one message. Four a second leaves room for the pongs.
	bookRequestInterval = 250 * time.Millisecond
	// bookMaxStreams is Binance's limit of streams on one connection.
	bookMaxStreams = 1024
	// bookConnStagger spaces the dialling of the connections: opening many at
	// once got new ones reset at connect for a while (measured 2026-12-18).
	bookConnStagger = 400 * time.Millisecond
	// bookConnLifetime is when a connection is replaced. Binance closes one after
	// 24 h, and a close it chose would come as a failure.
	bookConnLifetime = 23 * time.Hour
	// bookDialTimeout bounds the connect and the upgrade.
	bookDialTimeout = 10 * time.Second
	// bookReadLimit bounds a frame; a book ticker is about 200 bytes.
	bookReadLimit = 64 << 10

	// bookRatePerContract is how many messages a second the average contract
	// sends on its stream. Measured 2026-12-18: about 4,000 a second over 517
	// contracts (five runs from 3,600 to 4,400, issue #267), and 6.5 to 10 a
	// second a contract over the 773 USDT perpetuals that trade, the busiest
	// connection of four carrying up to 2,600 a second at the market's busiest. A
	// busy contract sends hundreds and a quiet one almost nothing, and the plan
	// only needs the sum, so it is planned at the top of that.
	bookRatePerContract = 10
	// defaultBookBudget is the messages a second a connection is planned to carry.
	// One that carried more than about 3,000 fell behind and was closed by
	// Binance, so this leaves half again for a busy market. It is a setting
	// (WithBookConnectionBudget): the ceiling was measured from one machine.
	defaultBookBudget = 2000
)

// errBookAge says that a connection was replaced for its age.
var errBookAge = errors.New("connection reached its age limit")

// bookUpdate is the newest book of one contract that a connection read.
type bookUpdate struct {
	// book is as CCXT's WatchBidsAsks would give it: the unified symbol, the
	// exchange's time, the best bid and ask and the sizes at them, in contracts.
	book ccxt.Ticker
	// at is when the frame was read, which is when Gembo received the quote.
	at time.Time
}

// bookFrame is what a book stream sends: a book ticker (e = "bookTicker"), or the
// answer to a request (id).
type bookFrame struct {
	Event     string `json:"e"`
	Symbol    string `json:"s"`
	Bid       string `json:"b"`
	BidQty    string `json:"B"`
	Ask       string `json:"a"`
	AskQty    string `json:"A"`
	EventTime int64  `json:"E"`
	TxTime    int64  `json:"T"`

	ID    *int64 `json:"id"`
	Code  int    `json:"code"`
	Msg   string `json:"msg"`
	Error *struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	} `json:"error"`
}

// refusal is what the frame says if it is Binance's refusal of a request.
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
	// CCXT stamps a book with the event time.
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

// bookConn is one WebSocket connection to Binance's book streams: the dial, the
// subscription, the reading and the book of each contract it has read. Its
// life is one wsfeed session. The reader never waits for whoever takes the
// books: it keeps the newest of each contract and the taker drains them (next),
// because Binance closes a connection whose reader falls behind.
type bookConn struct {
	logger *slog.Logger
	url    string
	// symbols is the unified symbol of each contract, by the id its frames state.
	symbols map[string]string
	streams []string

	interval time.Duration // between SUBSCRIBE requests
	lifetime time.Duration
	keepRaw  bool // keep each frame as its book's Info, for a recording

	ctx    context.Context
	cancel context.CancelCauseFunc
	opened chan struct{} // closed once the socket is open
	done   chan struct{} // closed when the connection is over; err is set by then
	err    error
	wake   chan struct{} // a book is waiting

	mu     sync.Mutex
	latest map[string]bookUpdate

	messages, conflated, unknown, malformed, acked atomic.Int64
}

// newBookConn prepares a connection to the streams of ids (market id by unified
// symbol). It dials when started.
func newBookConn(logger *slog.Logger, url string, ids map[string]string) *bookConn {
	symbols := make(map[string]string, len(ids))
	streams := make([]string, 0, len(ids))
	for symbol, id := range ids {
		symbols[strings.ToUpper(id)] = symbol
		streams = append(streams, strings.ToLower(id)+bookSuffix)
	}
	sort.Strings(streams)
	ctx, cancel := context.WithCancelCause(context.Background())
	return &bookConn{
		logger:   logger,
		url:      url,
		symbols:  symbols,
		streams:  streams,
		interval: bookRequestInterval,
		lifetime: bookConnLifetime,
		ctx:      ctx,
		cancel:   cancel,
		opened:   make(chan struct{}),
		done:     make(chan struct{}),
		wake:     make(chan struct{}, 1),
		latest:   make(map[string]bookUpdate),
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
			"streams", len(b.streams),
			"messages", b.messages.Load(),
			"conflated", b.conflated.Load(),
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

	stop := make(chan struct{})
	defer close(stop)
	age := time.AfterFunc(b.lifetime, func() { b.cancel(errBookAge) })
	defer age.Stop()
	go func() {
		select {
		case <-b.ctx.Done():
			_ = conn.Close() // ends the read below
		case <-stop:
		}
	}()
	go b.subscribe(conn, stop)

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

// subscribe asks for the streams in requests of at most bookStreamsPerRequest,
// bookRequestInterval apart.
func (b *bookConn) subscribe(conn *websocket.Conn, stop <-chan struct{}) {
	started := time.Now()
	id := 0
	for i := 0; i < len(b.streams); i += bookStreamsPerRequest {
		if i > 0 {
			select {
			case <-time.After(b.interval):
			case <-stop:
				return
			}
		}
		id++
		request := map[string]any{
			"method": "SUBSCRIBE",
			"params": b.streams[i:min(i+bookStreamsPerRequest, len(b.streams))],
			"id":     id,
		}
		if err := conn.WriteJSON(request); err != nil {
			b.cancel(fmt.Errorf("subscribe to book streams: %w", err))
			return
		}
	}
	b.logger.Info("book streams requested", "streams", len(b.streams), "requests", id, "took", time.Since(started))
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
			b.cancel(fmt.Errorf("binance refused a book stream request: %s", reason))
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
	b.mu.Lock()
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

// planBookShards spreads symbols, best first, over the fewest connections that
// keep each under budget messages a second, at perContract each. The contracts
// are dealt round robin, so that each connection gets a mix of busy and quiet
// ones (a connection of the busiest would be the one Binance closes). A
// connection holds at least one contract and never more than Binance's limit of
// streams.
func planBookShards(ranked []string, perContract, budget int) [][]string {
	if len(ranked) == 0 {
		return nil
	}
	perConn := min(max(budget/max(perContract, 1), 1), bookMaxStreams)
	n := (len(ranked) + perConn - 1) / perConn
	shards := make([][]string, n)
	for i, symbol := range ranked {
		shards[i%n] = append(shards[i%n], symbol)
	}
	return shards
}

// rankByVolume is symbols, the largest 24 h volume first. A symbol with no
// volume comes last, in the order given.
func rankByVolume(symbols []string, volume map[string]float64) []string {
	ranked := append([]string(nil), symbols...)
	sort.SliceStable(ranked, func(i, j int) bool { return volume[ranked[i]] > volume[ranked[j]] })
	return ranked
}
