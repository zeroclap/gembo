package whitebit

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/exchanges/base/venuetest"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// update is a bookTicker_update frame as WhiteBIT sends one (captured
// 2026-12-29), with one row.
func update(market string, updateTime float64, updateID int64, bid, ask string) string {
	return fmt.Sprintf(`{"method":"bookTicker_update","params":[[%f,%f,%q,%d,%q,"2.5",%q,"3.5"]],"id":null}`,
		updateTime, updateTime+0.001, market, updateID, bid, ask)
}

// eventually waits for ok, which tests read state a goroutine writes.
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

// fakeStream is WhiteBIT's WebSocket as far as the adapter uses it: it takes
// requests, answers them as the venue does, and sends what a test tells it to.
type fakeStream struct {
	srv *httptest.Server
	// answer is what the server replies to a request; the default accepts it, as
	// WhiteBIT does.
	answer func(id int, method string) string

	mu    sync.Mutex
	dials []*fakeDial
}

type request struct {
	ID     int    `json:"id"`
	Method string `json:"method"`
	Params []any  `json:"params"`
}

type fakeDial struct {
	ws *websocket.Conn

	writeMu  sync.Mutex
	mu       sync.Mutex
	requests []request
}

func newFakeStream(t *testing.T) *fakeStream {
	t.Helper()
	f := &fakeStream{}
	upgrader := websocket.Upgrader{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		d := &fakeDial{ws: ws}
		f.mu.Lock()
		f.dials = append(f.dials, d)
		f.mu.Unlock()
		f.readRequests(d)
		_ = ws.Close()
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeStream) url() string { return "ws" + strings.TrimPrefix(f.srv.URL, "http") }

func (f *fakeStream) readRequests(d *fakeDial) {
	for {
		var req request
		if err := d.ws.ReadJSON(&req); err != nil {
			return
		}
		d.mu.Lock()
		d.requests = append(d.requests, req)
		d.mu.Unlock()
		reply := fmt.Sprintf(`{"error":null,"result":{"status":"success"},"id":%d}`, req.ID)
		if req.Method == "ping" {
			reply = fmt.Sprintf(`{"error":null,"result":"pong","id":%d}`, req.ID)
		}
		if f.answer != nil {
			reply = f.answer(req.ID, req.Method)
		}
		_ = d.send(reply)
	}
}

func (f *fakeStream) dialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dials)
}

func (f *fakeStream) dial(n int) *fakeDial {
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

func (d *fakeDial) sent() []request {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]request(nil), d.requests...)
}

// drop closes the connection from the server's side.
func (d *fakeDial) drop() {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	_ = d.ws.Close()
}

func testBookConn(t *testing.T, f *fakeStream) *bookConn {
	t.Helper()
	conn := newBookConn(discardLogger(), f.url(), map[string]string{btc: "BTC_PERP", eth: "ETH_PERP"})
	conn.start()
	t.Cleanup(conn.close)
	return conn
}

// The connection asks for every market with one request that names none: the
// venue refuses a list and a second request would replace the first.
func TestBookConnSubscribesToEveryMarket(t *testing.T) {
	f := newFakeStream(t)
	testBookConn(t, f)

	eventually(t, "the subscribe request", func() bool { return f.dial(0) != nil && len(f.dial(0).sent()) > 0 })
	got := f.dial(0).sent()
	if len(got) != 1 || got[0].Method != "bookTicker_subscribe" || got[0].Params == nil || len(got[0].Params) != 0 {
		t.Errorf("requests = %+v, want one bookTicker_subscribe with an empty list", got)
	}
}

// The venue closes a connection it has heard nothing from for 60 s.
func TestBookConnPingsTheVenue(t *testing.T) {
	f := newFakeStream(t)
	conn := newBookConn(discardLogger(), f.url(), map[string]string{btc: "BTC_PERP"})
	conn.ping = 10 * time.Millisecond
	conn.start()
	t.Cleanup(conn.close)

	eventually(t, "two pings", func() bool {
		d := f.dial(0)
		if d == nil {
			return false
		}
		pings := 0
		for _, r := range d.sent() {
			if r.Method == "ping" {
				pings++
			}
		}
		return pings >= 2
	})
}

// Only the newest book of each contract is kept between two takes, and a row
// of another market (the stream carries spot too) is left out. A quote's time is
// that of the book's change, not of the message.
func TestBookConnKeepsTheNewestBookOfEachContract(t *testing.T) {
	f := newFakeStream(t)
	conn := testBookConn(t, f)
	eventually(t, "dial", func() bool { return f.dial(0) != nil })

	d := f.dial(0)
	for i, bid := range []string{"100.0", "101.0", "102.0"} {
		if err := d.send(update("BTC_PERP", 1000+float64(i), 10+int64(i), bid, "103.0")); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{
		update("BTC_USDT", 1000, 1, "99.0", "99.5"), // spot
		update("ETH_PERP", 1000.25, 20, "5.0", "5.1"),
	} {
		if err := d.send(s); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "five rows", func() bool { return conn.messages.Load() == 5 })

	books, err := conn.next()
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 2 {
		t.Fatalf("took %d books, want one for each of 2 contracts", len(books))
	}
	for _, u := range books {
		switch *u.book.Symbol {
		case btc:
			if *u.book.Bid != 102.0 || *u.book.Timestamp != 1_002_000 {
				t.Errorf("BTC book = bid %v at %v, want the newest: 102 at 1002000 ms", *u.book.Bid, *u.book.Timestamp)
			}
			if *u.book.BidVolume != 2.5 || *u.book.AskVolume != 3.5 {
				t.Errorf("BTC sizes = %v/%v, want 2.5/3.5 as stated", *u.book.BidVolume, *u.book.AskVolume)
			}
		case eth:
			if *u.book.Timestamp != 1_000_250 {
				t.Errorf("ETH time = %v, want the change's 1000250 ms", *u.book.Timestamp)
			}
		default:
			t.Errorf("a book of %q", *u.book.Symbol)
		}
	}
	if got := conn.other.Load(); got != 1 {
		t.Errorf("rows of other markets = %d, want 1", got)
	}
}

// The books sent on subscribing can be older than an update that came first.
func TestBookConnNeverReplacesANewerBookWithAnOlderOne(t *testing.T) {
	f := newFakeStream(t)
	conn := testBookConn(t, f)
	eventually(t, "dial", func() bool { return f.dial(0) != nil })
	d := f.dial(0)

	if err := d.send(update("BTC_PERP", 1000, 10, "100.0", "101.0")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a row", func() bool { return conn.messages.Load() == 1 })
	if _, err := conn.next(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		update("BTC_PERP", 999, 9, "90.0", "91.0"),   // an older change
		update("BTC_PERP", 1000, 10, "92.0", "93.0"), // the same one again
		update("BTC_PERP", 1000, 11, "94.0", "95.0"), // the next at the same time
	} {
		if err := d.send(s); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "four rows", func() bool { return conn.messages.Load() == 4 })
	books, err := conn.next()
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 1 || *books[0].book.Bid != 94.0 {
		t.Fatalf("books = %+v, want the one of the newest row, bid 94", books)
	}
	if got := conn.outOfOrder.Load(); got != 2 {
		t.Errorf("rows out of order = %d, want 2", got)
	}
}

// A row that cannot be read is counted and dropped. A side with nothing on it
// is the venue's own, and reads as 0.
func TestBookConnReadsWhatItCan(t *testing.T) {
	f := newFakeStream(t)
	conn := testBookConn(t, f)
	eventually(t, "dial", func() bool { return f.dial(0) != nil })
	d := f.dial(0)

	for _, s := range []string{
		`not json`,
		`{"method":"bookTicker_update","params":[[1000,1000,"BTC_PERP",1,"100","1"]],"id":null}`,
		`{"method":"bookTicker_update","params":[[1000,1000,"BTC_PERP",2,"abc","1","101","1"]],"id":null}`,
		`{"method":"bookTicker_update","params":[[1000,1000,"BTC_PERP",3,"NaN","1","101","1"]],"id":null}`,
		`{"method":"bookTicker_update","params":[[1000,1000,"BTC_PERP",4,"","","",""]],"id":null}`,
		`{"method":"bookTicker_update","params":[[0,1000,"BTC_PERP",5,"100","1","101","1"]],"id":null}`,
		`{"method":"bookTicker_update","params":[[1000,1000,"BTC_PERP",6,"","","101","1"]],"id":null}`,
	} {
		if err := d.send(s); err != nil {
			t.Fatal(err)
		}
	}
	books, err := conn.next()
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 1 || *books[0].book.Bid != 0 || *books[0].book.Ask != 101 || books[0].book.BidVolume != nil {
		t.Fatalf("books = %+v, want the one with an empty bid", books)
	}
	if got := conn.malformed.Load(); got != 6 {
		t.Errorf("malformed = %d, want 6", got)
	}
}

// An error from the venue ends the connection, and so does the venue closing it:
// wsfeed then opens another.
func TestBookConnEndsOnAnErrorAndOnAClose(t *testing.T) {
	t.Run("error", func(t *testing.T) {
		f := newFakeStream(t)
		f.answer = func(id int, _ string) string {
			return fmt.Sprintf(`{"error":{"code":1,"message":"invalid argument"},"result":null,"id":%d}`, id)
		}
		conn := testBookConn(t, f)
		_, err := conn.next()
		if err == nil || !strings.Contains(err.Error(), "invalid argument") {
			t.Errorf("next() = %v, want the venue's error", err)
		}
	})
	t.Run("close", func(t *testing.T) {
		f := newFakeStream(t)
		conn := testBookConn(t, f)
		eventually(t, "dial", func() bool { return f.dial(0) != nil && len(f.dial(0).sent()) > 0 })
		f.dial(0).drop()
		if _, err := conn.next(); err == nil {
			t.Error("next() after a close: no error")
		}
	})
}

// The raw row kept for a recording is where the sizes are looked for
// (venuetest.CheckTopOfBookSizes).
func TestParseBookKeepsTheRawRowForARecording(t *testing.T) {
	raw := json.RawMessage(`[1796694000.5,1796694000.6,"BTC_PERP",7,"48000.1","0.25","48000.2","0.5"]`)
	row, ok := parseRow(raw)
	if !ok {
		t.Fatal("the row was not read")
	}
	book, ok := row.parseBook(btc, raw, true)
	if !ok {
		t.Fatal("no book")
	}
	info, ok := book.Info.(map[string]any)
	if !ok {
		t.Fatalf("Info is a %T", book.Info)
	}
	for path, want := range map[string]string{"params.0.5": "0.25", "params.0.7": "0.5"} {
		if got, _ := venuetest.RawField(info, path); got != want {
			t.Errorf("%s = %v, want %s", path, got, want)
		}
	}
	if *book.Timestamp != 1_796_694_000_500 || book.Datetime == nil {
		t.Errorf("time %v / %v, want the change's", *book.Timestamp, book.Datetime)
	}
}
