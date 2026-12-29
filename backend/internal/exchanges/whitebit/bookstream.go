package whitebit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/gorilla/websocket"
)

// The top of book of every contract is read from WhiteBIT's bookTicker stream
// (issue #337), through a small WebSocket client of our own and not CCXT's.
//
// CCXT 4.5.92 connects to wss://api.whitebit.com/ws, which WhiteBIT stops on
// 2027-03-01, and its WatchBidsAsks takes one symbol. The venue's own
// bookTicker_subscribe takes either one market or, with no parameter, every
// market of the exchange, spot included; a list is refused and a second
// subscription replaces the first. So one connection subscribes to everything
// and keeps the contracts asked for. A measurement of 5 minutes on 2026-12-29
// read about 1,270 rows a second, 507 of them of the 391 perpetuals, each
// received 28 ms after its message time at the median and 36 ms at the 99th
// percentile; the connection was not closed and update ids never went back.
//
// A row states two times: when the book last changed and when the message was
// sent. A quote carries the first, so that a book that has not moved ages as one
// (ccxtutil and internal/domain judge a quote by SourceTime). On subscribing
// the venue sends the current book of every market, whose age is that of its
// last change: 3 s at the median and up to 45 minutes in that run.
//
// The venue closes a connection it has had no message from for 60 s, so the
// client sends its ping request every 30 s. A connection is a wsfeed session as
// the CCXT ones are: one that fails, goes quiet or stalls is thrown away and a
// new one opened, never reconnected.
//
// The reader never waits for whoever takes the books. It keeps the newest of each
// contract and the taker drains them (next), because a venue closes a connection
// whose reader falls behind.

const (
	// bookStreamURL is WhiteBIT's WebSocket endpoint. The old one, at
	// api.whitebit.com, stops on 2027-03-01.
	bookStreamURL = "wss://wss.whitebit.com/ws"
	// bookSubscribe asks for every market's best bid and ask when it names none,
	// and bookUpdateMethod is what the rows of the answer are sent as.
	bookSubscribe    = "bookTicker_subscribe"
	bookUpdateMethod = "bookTicker_update"
	// bookPingDefault is how often the client writes. The venue closes a
	// connection that has sent it nothing for 60 s.
	bookPingDefault = 30 * time.Second
	// bookDialTimeout bounds the connect and the upgrade.
	bookDialTimeout = 10 * time.Second
	// bookWriteTimeout bounds one write.
	bookWriteTimeout = 10 * time.Second
	// bookReadLimit bounds a frame. A row is about 150 bytes and was one to a
	// frame; this holds a frame of every market at once.
	bookReadLimit = 1 << 20
	// bookRowFields is the number of values of a row.
	bookRowFields = 8
)

// bookUpdate is the newest book of one contract that a connection read.
type bookUpdate struct {
	// book is as CCXT's WatchBidsAsks would give it: the unified symbol, the time
	// of the book's last change, the best bid and ask and the sizes at them. A
	// size is in base units, as WhiteBIT states it: a contract is one unit.
	book ccxt.Ticker
	// at is when the frame was read, which is when Gembo received the quote.
	at time.Time
}

// bookFrame is what the stream sends: rows of books (method and params), or the
// answer to a request (id, and error or result).
type bookFrame struct {
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
	ID     *int64            `json:"id"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// bookRow is one row of a bookTicker_update, which is a list: the time the book
// changed and the time the message was sent (seconds, with a fraction), the
// market, the update id, and the best bid, its size, the best ask and its size.
type bookRow struct {
	updateTime float64
	market     string
	updateID   int64
	bid        string
	bidQty     string
	ask        string
	askQty     string
}

func parseRow(raw json.RawMessage) (bookRow, bool) {
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil || len(values) < bookRowFields {
		return bookRow{}, false
	}
	var r bookRow
	var sent float64
	for i, into := range []any{&r.updateTime, &sent, &r.market, &r.updateID, &r.bid, &r.bidQty, &r.ask, &r.askQty} {
		if err := json.Unmarshal(values[i], into); err != nil {
			return bookRow{}, false
		}
	}
	return r, true
}

// parseSide reads a price and the size at it. An empty price is a side of the
// book with nothing on it, read as 0 and no size. It reports false for text that
// is no number.
func parseSide(price, qty string) (float64, *float64, bool) {
	if price == "" {
		return 0, nil, true
	}
	p, err := parseNumber(price)
	if err != nil {
		return 0, nil, false
	}
	size, err := parseNumber(qty)
	if err != nil {
		return p, nil, true
	}
	return p, &size, true
}

// parseNumber reads a price or size the venue wrote: a finite number, never
// negative.
func parseNumber(s string) (float64, error) {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("%q is not a price or size", s)
	}
	return v, nil
}

// parseBook is the book of a row, as ccxt.Ticker states one. raw is the row,
// kept in the ticker's Info, in a frame of its own, when the caller records it.
func (r bookRow) parseBook(symbol string, raw json.RawMessage, keepRaw bool) (ccxt.Ticker, bool) {
	bid, bidSize, bidOK := parseSide(r.bid, r.bidQty)
	ask, askSize, askOK := parseSide(r.ask, r.askQty)
	if !bidOK || !askOK || (bid == 0 && ask == 0) || !(r.updateTime > 0) {
		return ccxt.Ticker{}, false
	}
	ms := int64(r.updateTime * 1000)
	t := ccxt.Ticker{Symbol: &symbol, Bid: &bid, Ask: &ask, BidVolume: bidSize, AskVolume: askSize, Timestamp: &ms}
	if keepRaw {
		var row []any
		if json.Unmarshal(raw, &row) == nil {
			t.Info = map[string]any{"method": bookUpdateMethod, "params": []any{row}}
		}
		datetime := time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
		t.Datetime = &datetime
	}
	return t, true
}

// order says where a row stands in its contract's sequence.
type order struct{ updateTimeMicros, updateID int64 }

// after reports whether o is later than other: by the time of the book's change,
// then update id.
func (o order) after(other order) bool {
	if o.updateTimeMicros != other.updateTimeMicros {
		return o.updateTimeMicros > other.updateTimeMicros
	}
	return o.updateID > other.updateID
}

// bookConn is one WebSocket connection to the book stream: the dial, the
// subscription, the pings, the reading and the book of each contract it has
// read. Its life is one wsfeed session.
type bookConn struct {
	logger *slog.Logger
	url    string
	// symbols is the unified symbol of each wanted contract, by the market name
	// its rows state. A row of any other market is counted and dropped.
	symbols map[string]string

	ping    time.Duration
	keepRaw bool // keep each row as its book's Info, for a recording

	ctx    context.Context
	cancel context.CancelCauseFunc
	opened chan struct{} // closed once the socket is open
	done   chan struct{} // closed when the connection is over; err is set by then
	err    error
	wake   chan struct{} // a book is waiting

	mu     sync.Mutex
	latest map[string]bookUpdate // not yet taken
	seen   map[string]order      // the newest row accepted, kept after it is taken

	messages, conflated, outOfOrder, other, malformed, acked atomic.Int64
}

// newBookConn prepares a connection that reads the contracts of markets (the
// venue's name by unified symbol). It dials when started.
func newBookConn(logger *slog.Logger, url string, markets map[string]string) *bookConn {
	symbols := make(map[string]string, len(markets))
	for symbol, market := range markets {
		symbols[market] = symbol
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	return &bookConn{
		logger:  logger,
		url:     url,
		symbols: symbols,
		ping:    bookPingDefault,
		ctx:     ctx,
		cancel:  cancel,
		opened:  make(chan struct{}),
		done:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
		latest:  make(map[string]bookUpdate),
		seen:    make(map[string]order, len(symbols)),
	}
}

// start dials and reads in the background until close or a failure.
func (b *bookConn) start() {
	go func() {
		err := b.serve()
		if err == nil {
			err = errors.New("book connection ended")
		}
		b.cancel(err) // ends the pings
		b.err = err
		close(b.done)
		b.logger.Debug("book connection over",
			"contracts", len(b.symbols),
			"messages", b.messages.Load(),
			"conflated", b.conflated.Load(),
			"out_of_order", b.outOfOrder.Load(),
			"other_markets", b.other.Load(),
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
	go func() {
		select {
		case <-b.ctx.Done():
			_ = conn.Close() // ends the read below
		case <-stop:
		}
	}()

	if err := write(conn, 1, bookSubscribe); err != nil {
		return fmt.Errorf("subscribe to the book stream: %w", err)
	}
	// From here on the pings are the only writer.
	go b.keepAlive(conn)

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

// write sends one request with no parameters.
func write(conn *websocket.Conn, id int, method string) error {
	_ = conn.SetWriteDeadline(time.Now().Add(bookWriteTimeout))
	return conn.WriteJSON(map[string]any{"id": id, "method": method, "params": []any{}})
}

// keepAlive sends the venue's ping until the connection ends. A failed write ends
// the connection.
func (b *bookConn) keepAlive(conn *websocket.Conn) {
	ticker := time.NewTicker(b.ping)
	defer ticker.Stop()
	for id := 2; ; id++ {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			if err := write(conn, id, "ping"); err != nil {
				b.cancel(fmt.Errorf("write to the book stream: %w", err))
				return
			}
		}
	}
}

// handle takes one frame: its books are kept, an error ends the connection, and
// anything else (the answer to a request that was accepted, a pong) is ignored.
func (b *bookConn) handle(msg []byte, at time.Time) {
	var f bookFrame
	if err := json.Unmarshal(msg, &f); err != nil {
		b.malformed.Add(1)
		return
	}
	switch {
	case f.Error != nil:
		b.cancel(fmt.Errorf("whitebit refused a book stream request: code %d: %s", f.Error.Code, f.Error.Message))
	case f.Method == bookUpdateMethod:
		for _, row := range f.Params {
			b.book(row, at)
		}
	case f.ID != nil:
		b.acked.Add(1)
	}
}

// book keeps the book of one row.
func (b *bookConn) book(raw json.RawMessage, at time.Time) {
	row, ok := parseRow(raw)
	if !ok {
		b.malformed.Add(1)
		return
	}
	b.messages.Add(1)
	symbol, ok := b.symbols[row.market]
	if !ok {
		b.other.Add(1)
		return
	}
	book, ok := row.parseBook(symbol, raw, b.keepRaw)
	if !ok {
		b.malformed.Add(1)
		return
	}
	position := order{updateTimeMicros: int64(math.Round(row.updateTime * 1e6)), updateID: row.updateID}
	b.mu.Lock()
	// An older row must not replace a newer one that was already accepted, which
	// a snapshot sent after an update would be.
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
