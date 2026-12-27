package hyperliquid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/gorilla/websocket"
)

// The top of book of every contract is read from Hyperliquid's bbo subscription
// (issue #246), through a small WebSocket client of our own and not CCXT's,
// which has no call for it (4.5.92).
//
// The venue sends a contract's bbo only when it changes in a block, so a contract
// that does not move is quiet. A connection that receives nothing for 60 s is
// closed by the venue, so the client pings it. A connection is a wsfeed session
// as the CCXT ones are: one that fails, goes quiet or stalls is thrown away and a
// new one opened, never reconnected.
//
// The reader never waits for whoever takes the books. It keeps the newest of each
// contract and the taker drains them (next), because a venue closes a connection
// whose reader falls behind.

const (
	bookStreamURL = "wss://api.hyperliquid.xyz/ws"
	// bookPingDefault is between pings, half of the 60 s after which the venue
	// closes a connection it has sent nothing to.
	bookPingDefault = 30 * time.Second
	// bookPaceDefault spaces the subscriptions. The venue takes 2,000 messages a
	// minute from one address, and a connection sends one per contract.
	bookPaceDefault = 10 * time.Millisecond
	// bookDialTimeout bounds the connect and the upgrade.
	bookDialTimeout = 10 * time.Second
	// bookWriteTimeout bounds one request.
	bookWriteTimeout = 10 * time.Second
	// bookReadLimit bounds a frame; a bbo is about 150 bytes.
	bookReadLimit = 64 << 10
)

// bookUpdate is the newest book of one contract that a connection read.
type bookUpdate struct {
	// book is as CCXT's WatchBidsAsks would give it: the unified symbol, the
	// venue's time, the best bid and ask and the sizes at them. A size is in
	// units of the base asset. An empty side has a price of 0 and no size.
	book ccxt.Ticker
	// at is when the frame was read, which is when Gembo received the quote.
	at time.Time
}

// bookFrame is what the stream sends: the data of a channel, "bbo" for a book,
// "subscriptionResponse" for an accepted request, "pong" for a ping and "error"
// for a refusal.
type bookFrame struct {
	Channel string          `json:"channel"`
	Data    json.RawMessage `json:"data"`
}

// bboData is the data of a bbo frame.
type bboData struct {
	Coin string      `json:"coin"`
	Time int64       `json:"time"` // ms
	BBO  []*bboLevel `json:"bbo"`  // the best bid and ask; null for an empty side
}

type bboLevel struct {
	Px string `json:"px"`
	Sz string `json:"sz"`
}

// parse is the level's price and size, nil where it is missing or unreadable.
func (l *bboLevel) parse() (price, size *float64) {
	if l == nil {
		return nil, nil
	}
	if p, err := strconv.ParseFloat(l.Px, 64); err == nil && p > 0 {
		price = &p
	}
	if s, err := strconv.ParseFloat(l.Sz, 64); err == nil && s >= 0 {
		size = &s
	}
	return price, size
}

// parseBook is the book of a bbo frame, as ccxt.Ticker states one. raw is the
// frame's data, kept as the ticker's Info when the caller records it. A side that
// is empty has price 0, which replaces the price held before it: it is gone. A
// frame with neither side, or with a level that cannot be read, is no book.
func (d bboData) parseBook(symbol string, raw []byte, keepRaw bool) (ccxt.Ticker, bool) {
	if len(d.BBO) != 2 || d.Time <= 0 || (d.BBO[0] == nil && d.BBO[1] == nil) {
		return ccxt.Ticker{}, false
	}
	bid, bidSize := d.BBO[0].parse()
	ask, askSize := d.BBO[1].parse()
	if (d.BBO[0] != nil && bid == nil) || (d.BBO[1] != nil && ask == nil) {
		return ccxt.Ticker{}, false
	}
	if bid == nil {
		bid, bidSize = new(float64), nil
	}
	if ask == nil {
		ask, askSize = new(float64), nil
	}
	ms := d.Time
	t := ccxt.Ticker{Symbol: &symbol, Bid: bid, Ask: ask, BidVolume: bidSize, AskVolume: askSize, Timestamp: &ms}
	if keepRaw {
		var info map[string]any
		if json.Unmarshal(raw, &info) == nil {
			t.Info = info
		}
		datetime := time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
		t.Datetime = &datetime
	}
	return t, true
}

// bookConn is one WebSocket connection to the book stream: the dial, the
// subscriptions, the pings, the reading and the book of each contract it has
// read. Its life is one wsfeed session.
type bookConn struct {
	logger *slog.Logger
	url    string
	// symbols is the unified symbol of each wanted contract, by the coin its
	// frames state. A frame of any other coin is counted and dropped.
	symbols map[string]string

	ping, pace time.Duration
	keepRaw    bool // keep each frame's data as its book's Info, for a recording

	ctx    context.Context
	cancel context.CancelCauseFunc
	opened chan struct{} // closed once the socket is open
	done   chan struct{} // closed when the connection is over; err is set by then
	err    error
	wake   chan struct{} // a book is waiting

	mu     sync.Mutex
	latest map[string]bookUpdate // not yet taken
	seen   map[string]int64      // the time of the newest frame accepted

	messages, conflated, outOfOrder, unknown, malformed, acked, refused atomic.Int64
}

// newBookConn prepares a connection that reads the contracts of coins (the
// venue's name by unified symbol). It dials when started.
func newBookConn(logger *slog.Logger, url string, coins map[string]string) *bookConn {
	symbols := make(map[string]string, len(coins))
	for symbol, coin := range coins {
		symbols[coin] = symbol
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	return &bookConn{
		logger:  logger,
		url:     url,
		symbols: symbols,
		ping:    bookPingDefault,
		pace:    bookPaceDefault,
		ctx:     ctx,
		cancel:  cancel,
		opened:  make(chan struct{}),
		done:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
		latest:  make(map[string]bookUpdate),
		seen:    make(map[string]int64, len(symbols)),
	}
}

// start dials and reads in the background until close or a failure.
func (b *bookConn) start() {
	go func() {
		err := b.serve()
		if err == nil {
			err = errors.New("book connection ended")
		}
		b.cancel(err) // ends the writer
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
			"refused", b.refused.Load(),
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
	go func() {
		select {
		case <-b.ctx.Done():
			_ = conn.Close() // ends the read below
		case <-stop:
		}
	}()
	go b.write(conn)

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

// write sends the subscriptions and then the pings until the connection ends. It
// is the only writer of conn. A failed write ends the connection.
func (b *bookConn) write(conn *websocket.Conn) {
	send := func(request any) bool {
		_ = conn.SetWriteDeadline(time.Now().Add(bookWriteTimeout))
		if err := conn.WriteJSON(request); err != nil {
			b.cancel(fmt.Errorf("write to the book stream: %w", err))
			return false
		}
		return true
	}
	coins := make([]string, 0, len(b.symbols))
	for coin := range b.symbols {
		coins = append(coins, coin)
	}
	slices.Sort(coins)
	for _, coin := range coins {
		if !send(map[string]any{
			"method":       "subscribe",
			"subscription": map[string]any{"type": "bbo", "coin": coin},
		}) {
			return
		}
		select {
		case <-b.ctx.Done():
			return
		case <-time.After(b.pace):
		}
	}
	ticker := time.NewTicker(b.ping)
	defer ticker.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			if !send(map[string]any{"method": "ping"}) {
				return
			}
		}
	}
}

// handle takes one frame: a book is kept, a refusal is judged, and anything else
// (an accepted request, a pong) is ignored.
func (b *bookConn) handle(msg []byte, at time.Time) {
	var f bookFrame
	if err := json.Unmarshal(msg, &f); err != nil {
		b.malformed.Add(1)
		return
	}
	switch f.Channel {
	case "bbo":
		b.book(f.Data, at)
	case "error":
		b.refusal(f.Data)
	case "subscriptionResponse":
		b.acked.Add(1)
	}
}

// refusal takes the venue's error reply. A subscription asked for twice
// ("Already subscribed") changes nothing. One named "Invalid subscription" is
// about that request alone, so it is logged and the connection is kept. Any
// other, such as a limit or a request it cannot read, ends the connection, which
// wsfeed opens again with backoff.
//
// A coin the venue does not know gets no such reply: it closes the connection
// (observed 2026-12-27), so only listed coins are asked for (watchBooks).
func (b *bookConn) refusal(data json.RawMessage) {
	var reason string
	if err := json.Unmarshal(data, &reason); err != nil {
		reason = string(data)
	}
	switch {
	case strings.HasPrefix(reason, "Already subscribed"):
		return
	case strings.HasPrefix(reason, "Invalid subscription"):
		b.refused.Add(1)
		b.logger.Warn("hyperliquid refused a book subscription", "reason", reason)
	default:
		b.cancel(fmt.Errorf("hyperliquid refused a book stream request: %s", reason))
	}
}

// book keeps the book of a bbo frame's data.
func (b *bookConn) book(data json.RawMessage, at time.Time) {
	var d bboData
	if err := json.Unmarshal(data, &d); err != nil {
		b.malformed.Add(1)
		return
	}
	b.messages.Add(1)
	symbol, ok := b.symbols[d.Coin]
	if !ok {
		b.unknown.Add(1)
		return
	}
	book, ok := d.parseBook(symbol, data, b.keepRaw)
	if !ok {
		b.malformed.Add(1)
		return
	}
	b.mu.Lock()
	// An older block must not replace the newer that was already accepted.
	if d.Time < b.seen[symbol] {
		b.mu.Unlock()
		b.outOfOrder.Add(1)
		return
	}
	b.seen[symbol] = d.Time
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
