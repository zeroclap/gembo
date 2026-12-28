package binance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// frame is a bookTicker frame as Binance sends one.
func frame(id, bid, ask string, ts int64) string {
	return fmt.Sprintf(`{"e":"bookTicker","u":1,"s":%q,"ps":%q,"b":%q,"B":"2.5","a":%q,"A":"3.5","T":%d,"E":%d,"st":1}`,
		id, id, bid, ask, ts-1, ts)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("after 10 s: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// fakeBinance is Binance's book stream as far as the adapter uses it: it takes
// SUBSCRIBE requests, answers them, and sends what a test tells it to.
type fakeBinance struct {
	srv *httptest.Server
	// serve runs once a connection is accepted and its requests are being read.
	// The connection is closed when it returns. The default holds it open until
	// the client closes it.
	serve func(d *fakeDial)
	// answer is what the server replies to a request; the default accepts it.
	answer func(id int) string

	mu    sync.Mutex
	dials []*fakeDial
}

type fakeRequest struct {
	at      time.Time
	streams []string
}

type fakeDial struct {
	n  int // which dial this was, from 0
	at time.Time
	ws *websocket.Conn

	writeMu  sync.Mutex
	mu       sync.Mutex
	requests []fakeRequest
	readDone chan struct{} // closed when the client has gone
}

func newFakeBinance(t *testing.T) *fakeBinance {
	t.Helper()
	f := &fakeBinance{}
	upgrader := websocket.Upgrader{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		f.mu.Lock()
		d := &fakeDial{n: len(f.dials), at: time.Now(), ws: ws, readDone: make(chan struct{})}
		f.dials = append(f.dials, d)
		f.mu.Unlock()
		go f.readRequests(d)
		if f.serve != nil {
			f.serve(d)
		} else {
			<-d.readDone
		}
		_ = ws.Close()
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeBinance) url() string { return "ws" + strings.TrimPrefix(f.srv.URL, "http") }

func (f *fakeBinance) readRequests(d *fakeDial) {
	defer close(d.readDone)
	for {
		var req struct {
			Method string   `json:"method"`
			Params []string `json:"params"`
			ID     int      `json:"id"`
		}
		if err := d.ws.ReadJSON(&req); err != nil {
			return
		}
		d.mu.Lock()
		d.requests = append(d.requests, fakeRequest{at: time.Now(), streams: req.Params})
		d.mu.Unlock()
		reply := fmt.Sprintf(`{"result":null,"id":%d}`, req.ID)
		if f.answer != nil {
			reply = f.answer(req.ID)
		}
		_ = d.send(reply)
	}
}

func (f *fakeBinance) dialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dials)
}

func (f *fakeBinance) dial(n int) *fakeDial {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n >= len(f.dials) {
		return nil
	}
	return f.dials[n]
}

func (d *fakeDial) send(s string) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	return d.ws.WriteMessage(websocket.TextMessage, []byte(s))
}

func (d *fakeDial) gotRequests() []fakeRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.requests)
}

// waitRequests blocks until the client has sent n requests, and returns them.
func (d *fakeDial) waitRequests(t *testing.T, n int) []fakeRequest {
	t.Helper()
	eventually(t, fmt.Sprintf("the client sent %d requests", n), func() bool { return len(d.gotRequests()) >= n })
	return d.gotRequests()
}

func (d *fakeDial) streams() []string {
	var out []string
	for _, r := range d.gotRequests() {
		out = append(out, r.streams...)
	}
	return out
}

// idsOf is the market id of each of n symbols, BTC first: "S0/USDT:USDT" is
// S0USDT.
func idsOf(n int) (symbols []string, ids map[string]string) {
	ids = make(map[string]string, n)
	for i := range n {
		symbol, id := fmt.Sprintf("S%d/USDT:USDT", i), fmt.Sprintf("S%dUSDT", i)
		symbols = append(symbols, symbol)
		ids[symbol] = id
	}
	return symbols, ids
}

func testConn(t *testing.T, f *fakeBinance, ids map[string]string) *bookConn {
	t.Helper()
	b := newBookConn(discardLogger(), f.url(), ids)
	b.interval = 20 * time.Millisecond
	t.Cleanup(b.close)
	return b
}

func TestBookConnReadsTheBooksOfItsStreams(t *testing.T) {
	f := newFakeBinance(t)
	f.serve = func(d *fakeDial) {
		d.waitRequestsOrGone()
		_ = d.send(frame("BTCUSDT", "100.5", "100.6", 1_000))
		_ = d.send(frame("ETHUSDT", "10", "11", 2_000))
		_ = d.send(frame("XYZUSDT", "1", "2", 3_000))                                              // not subscribed
		_ = d.send(`{"e":"bookTicker","s":"BTCUSDT","b":"oops","B":"1","a":"2","A":"1","E":4000}`) // not a number
		_ = d.send(`not json`)                                                                     // nor this
		_ = d.send(`{"e":"bookTicker","s":"ETHUSDT","b":"10","B":"1","a":"11","A":"1","T":2500}`)  // no event time
		<-d.readDone
	}
	b := testConn(t, f, map[string]string{btc: "BTCUSDT", eth: "ETHUSDT"})
	b.keepRaw = true
	before := time.Now()
	b.start()

	got := map[string]bookUpdate{}
	for len(got) < 2 || got[eth].book.Timestamp == nil || *got[eth].book.Timestamp != 2500 {
		books, err := b.next()
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		for _, u := range books {
			got[*u.book.Symbol] = u
		}
	}

	select {
	case <-b.opened:
	default:
		t.Error("the connection delivered books but never said it was open")
	}
	u := got[btc]
	if *u.book.Bid != 100.5 || *u.book.Ask != 100.6 || *u.book.BidVolume != 2.5 || *u.book.AskVolume != 3.5 {
		t.Errorf("btc book = %+v", u.book)
	}
	if *u.book.Timestamp != 1_000 {
		t.Errorf("btc timestamp = %d, want the event time 1000", *u.book.Timestamp)
	}
	if u.at.Before(before) || time.Since(u.at) > 10*time.Second {
		t.Errorf("read at %v, not when the frame came in", u.at)
	}
	// The frame is kept as it came, for a recording.
	info, ok := u.book.Info.(map[string]any)
	if !ok || info["b"] != "100.5" || info["e"] != "bookTicker" || u.book.Datetime == nil || *u.book.Datetime != "1970-01-01T00:00:01.000Z" {
		t.Errorf("info = %#v, datetime = %v", u.book.Info, u.book.Datetime)
	}
	// With no event time the transaction time stands in.
	if *got[eth].book.Timestamp != 2500 {
		t.Errorf("eth timestamp = %d, want the transaction time 2500", *got[eth].book.Timestamp)
	}
	if b.unknown.Load() != 1 || b.malformed.Load() != 2 {
		t.Errorf("unknown = %d, malformed = %d, want 1 and 2", b.unknown.Load(), b.malformed.Load())
	}
}

// waitRequestsOrGone is for the fake's serve functions: the client has asked.
func (d *fakeDial) waitRequestsOrGone() {
	for {
		d.mu.Lock()
		n := len(d.requests)
		d.mu.Unlock()
		select {
		case <-d.readDone:
			return
		default:
		}
		if n > 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func TestBookConnAsksForItsStreamsWithinBinancesLimits(t *testing.T) {
	_, ids := idsOf(170)
	f := newFakeBinance(t)
	b := testConn(t, f, ids)
	b.interval = 40 * time.Millisecond
	b.start()

	eventually(t, "the connection was accepted", func() bool { return f.dialCount() == 1 })
	requests := f.dial(0).waitRequests(t, 4)

	var sizes []int
	var all []string
	for _, r := range requests {
		sizes = append(sizes, len(r.streams))
		all = append(all, r.streams...)
	}
	if !slices.Equal(sizes, []int{50, 50, 50, 20}) {
		t.Errorf("requests of %v streams, want 50, 50, 50 and 20", sizes)
	}
	for i := 1; i < len(requests); i++ {
		// A lower bound: a request is never sent sooner than the interval.
		if gap := requests[i].at.Sub(requests[i-1].at); gap < 30*time.Millisecond {
			t.Errorf("request %d came %s after the one before, want at least the 40 ms interval", i, gap)
		}
	}
	slices.Sort(all)
	if len(slices.Compact(slices.Clone(all))) != 170 {
		t.Errorf("%d distinct streams asked for, want 170", len(slices.Compact(all)))
	}
	for _, s := range all {
		id, channel, _ := strings.Cut(s, "@")
		if id != strings.ToLower(id) || !strings.HasSuffix(id, "usdt") || channel != "bookTicker" {
			t.Fatalf("stream %q is not <lower-case id>@bookTicker", s)
		}
	}
}

// Binance closes a connection whose reader falls behind, so a consumer that
// takes its time must not slow the reading, and must get the newest books.
func TestBookConnReadsOnWhileNobodyTakesTheBooks(t *testing.T) {
	const frames = 20_000
	f := newFakeBinance(t)
	f.serve = func(d *fakeDial) {
		d.waitRequestsOrGone()
		for i := range frames {
			id := []string{"BTCUSDT", "ETHUSDT", "SOLUSDT"}[i%3]
			if d.send(frame(id, fmt.Sprint(100+i), fmt.Sprint(200+i), int64(1_000+i))) != nil {
				return
			}
		}
		<-d.readDone
	}
	b := testConn(t, f, map[string]string{btc: "BTCUSDT", eth: "ETHUSDT", "SOL/USDT:USDT": "SOLUSDT"})
	b.start()

	eventually(t, "every frame was read with nobody taking the books", func() bool { return b.messages.Load() == frames })
	books, err := b.next()
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 3 {
		t.Fatalf("got %d books, want the newest of each of the 3 contracts", len(books))
	}
	for _, u := range books {
		if ts := *u.book.Timestamp; ts < frames+1_000-3 {
			t.Errorf("%s: book from %d, want one of the last three frames", *u.book.Symbol, ts)
		}
	}
	if got := b.conflated.Load(); got != frames-3 {
		t.Errorf("conflated %d, want %d", got, frames-3)
	}
}

func TestBookConnEnds(t *testing.T) {
	_, ids := idsOf(3)
	for name, tc := range map[string]struct {
		serve    func(d *fakeDial)
		answer   func(id int) string
		lifetime time.Duration
		want     string
		is       error
	}{
		"when Binance refuses a request": {
			answer: func(id int) string {
				return fmt.Sprintf(`{"error":{"code":2,"msg":"Invalid request: too many"},"id":%d}`, id)
			},
			want: "refused a book stream request: code 2: Invalid request: too many",
		},
		"when Binance refuses with a bare code": {
			answer: func(id int) string { return `{"code":3,"msg":"Invalid JSON"}` },
			want:   "code 3: Invalid JSON",
		},
		"when Binance closes the connection": {
			serve: func(d *fakeDial) { d.waitRequestsOrGone() },
			want:  "read book stream",
		},
		"at its age": {
			lifetime: 100 * time.Millisecond,
			is:       errBookAge,
			want:     "age limit",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeBinance(t)
			f.serve, f.answer = tc.serve, tc.answer
			b := testConn(t, f, ids)
			if tc.lifetime > 0 {
				b.lifetime = tc.lifetime
			}
			b.start()

			var err error
			for err == nil {
				_, err = b.next()
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to say %q", err, tc.want)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("error = %v, want %v", err, tc.is)
			}
			if _, again := b.next(); again == nil {
				t.Error("a connection that is over gave a book")
			}
		})
	}
}

func TestBookConnCloseEndsAWaitingNext(t *testing.T) {
	f := newFakeBinance(t)
	b := testConn(t, f, map[string]string{btc: "BTCUSDT"})
	b.start()
	eventually(t, "the connection was accepted", func() bool { return f.dialCount() == 1 })

	result := make(chan error, 1)
	go func() {
		_, err := b.next()
		result <- err
	}()
	time.Sleep(20 * time.Millisecond)
	b.close()

	select {
	case err := <-result:
		if err == nil {
			t.Fatal("next returned a book from a connection that was closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close did not end a waiting next")
	}
	select {
	case <-f.dial(0).readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("close left the socket open")
	}
}

func TestBookConnThatCannotDial(t *testing.T) {
	f := newFakeBinance(t)
	url := f.url()
	f.srv.Close()
	b := newBookConn(discardLogger(), url, map[string]string{btc: "BTCUSDT"})
	b.start()

	_, err := b.next()
	if err == nil || !strings.Contains(err.Error(), "dial book stream") {
		t.Fatalf("error = %v, want a dial error", err)
	}
	select {
	case <-b.opened:
		t.Error("a connection that never dialled said it was open")
	default:
	}
}

// newBookClient is a client whose book streams are the fake's, with the markets
// the symbols name.
func newBookClient(t *testing.T, f *fakeBinance, symbols []string, ids map[string]string) *Client {
	t.Helper()
	c := New(discardLogger())
	c.bookURL = f.url()
	c.bookStagger = 30 * time.Millisecond
	c.bookInterval = 10 * time.Millisecond
	if err := c.markets.Load(func(...any) (map[string]ccxt.MarketInterface, error) {
		markets := make(map[string]ccxt.MarketInterface, len(ids))
		for symbol, id := range ids {
			markets[symbol] = ccxt.MarketInterface{Id: new(id), Symbol: symbol}
		}
		return markets, nil
	}); err != nil {
		t.Fatal(err)
	}
	// The busiest first.
	c.volumes = func(context.Context) (map[string]float64, error) {
		volume := make(map[string]float64, len(symbols))
		for i, symbol := range symbols {
			volume[symbol] = float64(len(symbols) - i)
		}
		return volume, nil
	}
	return c
}

func runBooks(t *testing.T, c *Client, symbols []string) (<-chan []bookUpdate, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan []bookUpdate, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.watchBooks(ctx, symbols, out)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("watchBooks did not stop when cancelled")
		}
	})
	return out, cancel
}

// No connection is asked for more contracts than its budget allows, each
// contract is on exactly one, and the busiest are on different ones.
func TestEveryConnectionCarriesNoMoreThanItsBudget(t *testing.T) {
	symbols, ids := idsOf(600)
	f := newFakeBinance(t)
	c := newBookClient(t, f, symbols, ids)
	c.bookBudget = 1000 // 100 contracts at the 10 a second each is expected to send
	runBooks(t, c, symbols)

	const want = 6 // 600 contracts, 100 to a connection
	eventually(t, "every connection was dialled", func() bool { return f.dialCount() == want })
	var perConn [][]string
	for n := range want {
		d := f.dial(n)
		eventually(t, "the connection asked for its streams", func() bool { return len(d.streams()) >= 100 })
		perConn = append(perConn, d.streams())
	}

	seen := map[string]int{}
	for n, streams := range perConn {
		if load := len(streams) * bookRatePerContract; load > c.bookBudget {
			t.Errorf("connection %d is asked for %d streams, %d messages a second expected, over its budget of %d", n, len(streams), load, c.bookBudget)
		}
		for _, s := range streams {
			seen[s]++
		}
	}
	if len(seen) != 600 {
		t.Errorf("%d streams asked for, want 600", len(seen))
	}
	for s, n := range seen {
		if n != 1 {
			t.Errorf("%s is on %d connections", s, n)
		}
	}
	// S0 to S5 have the largest volumes, and none shares a connection with another.
	where := map[int]string{}
	for n, streams := range perConn {
		for _, top := range []string{"s0usdt", "s1usdt", "s2usdt", "s3usdt", "s4usdt", "s5usdt"} {
			if slices.Contains(streams, top+"@bookTicker") {
				if other, dup := where[n]; dup {
					t.Errorf("the busiest contracts %s and %s share connection %d", other, top, n)
				}
				where[n] = top
			}
		}
	}
	if len(where) != want {
		t.Errorf("the six busiest contracts are on %d connections, want %d", len(where), want)
	}
	// The connections are dialled apart, as Binance resets a crowd that arrives at once.
	for n := 1; n < want; n++ {
		if gap := f.dial(n).at.Sub(f.dial(n - 1).at); gap < 20*time.Millisecond {
			t.Errorf("connection %d was dialled %s after the one before, want at least the 30 ms stagger", n, gap)
		}
	}
}

// A connection that goes quiet is thrown away and a new one opened, which asks
// for the same streams and delivers.
func TestAQuietConnectionIsReplaced(t *testing.T) {
	symbols, ids := idsOf(3)
	f := newFakeBinance(t)
	f.serve = func(d *fakeDial) {
		d.waitRequestsOrGone()
		if d.n == 0 {
			_ = d.send(frame("S0USDT", "100", "101", 1_000))
			<-d.readDone // and goes silent
			return
		}
		for i := int64(0); ; i++ {
			if d.send(frame("S0USDT", "100", "101", 2_000+i)) != nil {
				return
			}
			select {
			case <-d.readDone:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	c := newBookClient(t, f, symbols, ids)
	c.wsTiming = wsfeed.Timing{Idle: 300 * time.Millisecond, Check: 30 * time.Millisecond, Reconnect: 20 * time.Millisecond, ReconnectMax: 50 * time.Millisecond}
	out, _ := runBooks(t, c, symbols)

	var fromSecond bool
	deadline := time.After(15 * time.Second)
	for !fromSecond {
		select {
		case books := <-out:
			for _, u := range books {
				fromSecond = fromSecond || *u.book.Timestamp >= 2_000
			}
		case <-deadline:
			t.Fatalf("no book from a second connection; %d dials", f.dialCount())
		}
	}
	if f.dialCount() < 2 {
		t.Fatalf("%d dials, want the quiet connection replaced", f.dialCount())
	}
	select {
	case <-f.dial(0).readDone:
	case <-time.After(5 * time.Second):
		t.Error("the quiet connection was left open")
	}
	if first, second := f.dial(0).streams(), f.dial(1).streams(); !slices.Equal(first, second) {
		t.Errorf("the replacement asked for %v, the first for %v", second, first)
	}
}

// Binance closes a connection without saying why when its reader falls behind
// (close 1006, measured 2026-12-18). The connection is replaced, asks for the
// same streams, and the books go on.
func TestAConnectionThatBinanceClosesIsReplaced(t *testing.T) {
	symbols, ids := idsOf(3)
	f := newFakeBinance(t)
	f.serve = func(d *fakeDial) {
		d.waitRequestsOrGone()
		if d.n == 0 {
			_ = d.send(frame("S0USDT", "100", "101", 1_000))
			time.Sleep(50 * time.Millisecond)
			return // closed with no close frame
		}
		for i := int64(0); ; i++ {
			if d.send(frame("S0USDT", "100", "101", 2_000+i)) != nil {
				return
			}
			select {
			case <-d.readDone:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	c := newBookClient(t, f, symbols, ids)
	c.wsTiming = wsfeed.Timing{Reconnect: 20 * time.Millisecond, ReconnectMax: 50 * time.Millisecond}
	out, _ := runBooks(t, c, symbols)

	var before, after bool
	deadline := time.After(15 * time.Second)
	for !after {
		select {
		case books := <-out:
			for _, u := range books {
				before = before || *u.book.Timestamp == 1_000
				after = after || *u.book.Timestamp >= 2_000
			}
		case <-deadline:
			t.Fatalf("books before the close: %v, after it: %v; %d dials", before, after, f.dialCount())
		}
	}
	if first, second := f.dial(0).streams(), f.dial(1).streams(); !slices.Equal(first, second) {
		t.Errorf("the replacement asked for %v, the first for %v", second, first)
	}
}

// A connection is replaced before Binance's 24 hours are up, and the books go on.
func TestAConnectionIsReplacedAtItsAge(t *testing.T) {
	symbols, ids := idsOf(2)
	f := newFakeBinance(t)
	f.serve = func(d *fakeDial) {
		d.waitRequestsOrGone()
		for i := int64(0); ; i++ {
			if d.send(frame("S0USDT", "100", "101", 1_000*int64(d.n+1)+i)) != nil {
				return
			}
			select {
			case <-d.readDone:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	c := newBookClient(t, f, symbols, ids)
	c.bookLifetime = 200 * time.Millisecond
	c.wsTiming = wsfeed.Timing{Reconnect: 20 * time.Millisecond, ReconnectMax: 50 * time.Millisecond}
	out, _ := runBooks(t, c, symbols)

	var generations = map[int64]bool{}
	deadline := time.After(15 * time.Second)
	for len(generations) < 3 {
		select {
		case books := <-out:
			for _, u := range books {
				generations[*u.book.Timestamp/1_000] = true
			}
		case <-deadline:
			t.Fatalf("books came from %d connections, want 3 in a row", len(generations))
		}
	}
}

func TestPlanBookShards(t *testing.T) {
	symbols := func(n int) []string {
		s, _ := idsOf(n)
		return s
	}

	t.Run("517 contracts are three connections of about 172", func(t *testing.T) {
		shards := planBookShards(symbols(517), bookRatePerContract, defaultBookBudget)
		if len(shards) != 3 {
			t.Fatalf("%d connections, want 3", len(shards))
		}
		for _, s := range shards {
			if len(s) < 172 || len(s) > 173 {
				t.Errorf("a connection of %d contracts, want 172 or 173", len(s))
			}
		}
	})
	t.Run("a connection never exceeds its budget or the limit of streams", func(t *testing.T) {
		for _, budget := range []int{bookRatePerContract, 100, 1000, defaultBookBudget, 5000, 100_000} {
			for _, n := range []int{1, 2, 49, 50, 249, 250, 251, 500, 517, 1023, 1024, 1025, 3000} {
				shards := planBookShards(symbols(n), bookRatePerContract, budget)
				total, fewest := 0, n/len(shards)
				for _, s := range shards {
					total += len(s)
					if len(s)*bookRatePerContract > budget {
						t.Errorf("%d contracts, budget %d: a connection of %d is expected to send %d a second", n, budget, len(s), len(s)*bookRatePerContract)
					}
					if len(s) > bookMaxStreams {
						t.Errorf("%d contracts, budget %d: a connection holds %d streams, over Binance's %d", n, budget, len(s), bookMaxStreams)
					}
					fewest = min(fewest, len(s))
				}
				if total != n {
					t.Errorf("%d contracts, budget %d: %d placed", n, budget, total)
				}
				// Connections are as few as the budget allows: no two together
				// would fit in one, so the plan does not spread thinner than it
				// must.
				if len(shards) > 1 && (n+len(shards)-2)/(len(shards)-1) <= min(budget/bookRatePerContract, bookMaxStreams) {
					t.Errorf("%d contracts, budget %d: %d connections where %d would do", n, budget, len(shards), len(shards)-1)
				}
			}
		}
	})
	t.Run("a budget under one contract's rate still gives each connection a contract", func(t *testing.T) {
		shards := planBookShards(symbols(3), bookRatePerContract, 1)
		if len(shards) != 3 {
			t.Errorf("%d connections, want one for each of 3 contracts", len(shards))
		}
	})
	t.Run("the busiest contracts are dealt to different connections in turn", func(t *testing.T) {
		shards := planBookShards(symbols(10), 8, 24) // 80 messages, 4 connections
		if len(shards) != 4 {
			t.Fatalf("%d connections, want 4", len(shards))
		}
		want := [][]string{{"S0/USDT:USDT", "S4/USDT:USDT", "S8/USDT:USDT"}, {"S1/USDT:USDT", "S5/USDT:USDT", "S9/USDT:USDT"}, {"S2/USDT:USDT", "S6/USDT:USDT"}, {"S3/USDT:USDT", "S7/USDT:USDT"}}
		if fmt.Sprint(shards) != fmt.Sprint(want) {
			t.Errorf("shards = %v, want %v", shards, want)
		}
	})
	t.Run("a higher budget needs fewer connections", func(t *testing.T) {
		if got := len(planBookShards(symbols(517), bookRatePerContract, 10_000)); got != 1 {
			t.Errorf("%d connections at a budget of 10,000, want 1", got)
		}
	})
	t.Run("nothing to plan", func(t *testing.T) {
		if got := planBookShards(nil, bookRatePerContract, defaultBookBudget); got != nil {
			t.Errorf("shards = %v, want none", got)
		}
	})
}

func TestRankByVolume(t *testing.T) {
	symbols := []string{"a", "b", "c", "d", "e"}
	volume := map[string]float64{"c": 30, "a": 10, "e": 20}

	got := rankByVolume(symbols, volume)

	// The ones with no volume come after, in the order given.
	if want := []string{"c", "e", "a", "b", "d"}; !slices.Equal(got, want) {
		t.Errorf("ranked = %v, want %v", got, want)
	}
	if !slices.Equal(symbols, []string{"a", "b", "c", "d", "e"}) {
		t.Errorf("the symbols given were reordered: %v", symbols)
	}
}

func TestVolumesThatCannotBeReadLeaveTheOrderGiven(t *testing.T) {
	// Made outside the bubble: a CCXT instance has goroutines that never end.
	c := New(discardLogger())
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		c.volumes = func(context.Context) (map[string]float64, error) {
			attempts++
			return nil, errors.New("rate limited")
		}
		symbols := []string{"x", "y", "z"}

		got := c.rankByVolume(t.Context(), symbols)

		if !slices.Equal(got, symbols) || attempts != volumeAttempts {
			t.Fatalf("ranked %v after %d attempts, want the order given after %d", got, attempts, volumeAttempts)
		}
	})
}

func TestVolumesThatAreReadSecondTimeRank(t *testing.T) {
	// Made outside the bubble: a CCXT instance has goroutines that never end.
	c := New(discardLogger())
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		c.volumes = func(context.Context) (map[string]float64, error) {
			if attempts++; attempts == 1 {
				return nil, errors.New("timeout")
			}
			return map[string]float64{"y": 5, "z": 1}, nil
		}
		if got := c.rankByVolume(t.Context(), []string{"x", "z", "y"}); !slices.Equal(got, []string{"y", "z", "x"}) {
			t.Errorf("ranked = %v, want y, z, x", got)
		}
	})
}

func TestARefusalFrameIsNotABook(t *testing.T) {
	var f bookFrame
	if err := json.Unmarshal([]byte(`{"result":null,"id":1}`), &f); err != nil {
		t.Fatal(err)
	}
	if _, refused := f.refusal(); refused || f.Event == "bookTicker" {
		t.Errorf("an accepted request read as %+v", f)
	}
}

func TestTheBookConnectionBudgetIsASetting(t *testing.T) {
	if got := New(discardLogger()).bookBudget; got != defaultBookBudget {
		t.Errorf("default budget = %d, want %d", got, defaultBookBudget)
	}
	if got := New(discardLogger(), WithBookConnectionBudget(500)).bookBudget; got != 500 {
		t.Errorf("budget with the option = %d, want 500", got)
	}
	// Zero is what an unset config key gives: the default stands.
	if got := New(discardLogger(), WithBookConnectionBudget(0)).bookBudget; got != defaultBookBudget {
		t.Errorf("budget with 0 = %d, want the default %d", got, defaultBookBudget)
	}
}
