package aster

import (
	"encoding/json"
	"errors"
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
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// frame is a bookTicker frame as Aster sends one (captured 2026-12-18): the
// event time is a few ms after the transaction time.
func frame(id string, updateID, eventTime int64, bid, ask string) string {
	return fmt.Sprintf(`{"e":"bookTicker","u":%d,"s":%q,"b":%q,"B":"2.5","a":%q,"A":"3.5","T":%d,"E":%d}`,
		updateID, id, bid, ask, eventTime-28, eventTime)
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

// fakeAster is Aster's book stream as far as the adapter uses it: it takes the
// SUBSCRIBE request, answers it as the venue does, and sends what a test tells
// it to.
type fakeAster struct {
	srv *httptest.Server
	// answer is what the server replies to a request; the default accepts it, as
	// Aster does, with no refusal even for a stream that does not exist.
	answer func(id int) string

	mu    sync.Mutex
	dials []*fakeDial
}

type fakeDial struct {
	ws *websocket.Conn

	writeMu  sync.Mutex
	mu       sync.Mutex
	requests [][]string // the streams of each request
	readDone chan struct{}
}

func newFakeAster(t *testing.T) *fakeAster {
	t.Helper()
	f := &fakeAster{}
	upgrader := websocket.Upgrader{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		d := &fakeDial{ws: ws, readDone: make(chan struct{})}
		f.mu.Lock()
		f.dials = append(f.dials, d)
		f.mu.Unlock()
		f.readRequests(d)
		_ = ws.Close()
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAster) url() string { return "ws" + strings.TrimPrefix(f.srv.URL, "http") }

func (f *fakeAster) readRequests(d *fakeDial) {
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
		d.requests = append(d.requests, req.Params)
		d.mu.Unlock()
		reply := fmt.Sprintf(`{"id":%d,"result":null}`, req.ID)
		if f.answer != nil {
			reply = f.answer(req.ID)
		}
		_ = d.send(reply)
	}
}

func (f *fakeAster) dialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dials)
}

func (f *fakeAster) dial(n int) *fakeDial {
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

func (d *fakeDial) streams() [][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([][]string(nil), d.requests...)
}

// drop closes the connection from the server's side.
func (d *fakeDial) drop() {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	_ = d.ws.Close()
}

func testBookConn(t *testing.T, f *fakeAster) *bookConn {
	t.Helper()
	conn := newBookConn(discardLogger(), f.url(), map[string]string{"BTC/USDT:USDT": "BTCUSDT", "ETH/USDT:USDT": "ETHUSDT"})
	conn.start()
	t.Cleanup(conn.close)
	return conn
}

// The connection asks for the one aggregate stream, once: Aster's connection
// takes 200 streams and the aggregate needs none of them.
func TestBookConnSubscribesToTheAggregateStream(t *testing.T) {
	f := newFakeAster(t)
	testBookConn(t, f)

	eventually(t, "the SUBSCRIBE request", func() bool { return f.dial(0) != nil && len(f.dial(0).streams()) > 0 })
	got := f.dial(0).streams()
	if len(got) != 1 || len(got[0]) != 1 || got[0][0] != "!bookTicker" {
		t.Errorf("requests = %v, want one for !bookTicker", got)
	}
}

// Only the newest book of each contract is kept between two takes, and the
// events are those of the venue: the book carries the event time, in
// contracts as Aster states them.
func TestBookConnKeepsTheNewestBookOfEachContract(t *testing.T) {
	f := newFakeAster(t)
	conn := testBookConn(t, f)
	eventually(t, "dial", func() bool { return f.dial(0) != nil })

	d := f.dial(0)
	for i, bid := range []string{"100.0", "101.0", "102.0"} {
		if err := d.send(frame("BTCUSDT", 10+int64(i), 1_000+int64(i), bid, "103.0")); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.send(frame("ETHUSDT", 20, 1_000, "5.0", "5.1")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "four messages", func() bool { return conn.messages.Load() == 4 })

	books, err := conn.next()
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 2 {
		t.Fatalf("took %d books, want one for each of 2 contracts", len(books))
	}
	for _, u := range books {
		switch *u.book.Symbol {
		case "BTC/USDT:USDT":
			if *u.book.Bid != 102.0 || *u.book.Timestamp != 1_002 {
				t.Errorf("BTC book = bid %v at %v, want the newest: 102 at 1002", *u.book.Bid, *u.book.Timestamp)
			}
			if *u.book.BidVolume != 2.5 || *u.book.AskVolume != 3.5 {
				t.Errorf("BTC sizes = %v/%v, want 2.5/3.5 as stated", *u.book.BidVolume, *u.book.AskVolume)
			}
		case "ETH/USDT:USDT":
			if *u.book.Bid != 5.0 {
				t.Errorf("ETH bid = %v, want 5", *u.book.Bid)
			}
		default:
			t.Errorf("unexpected book for %s", *u.book.Symbol)
		}
		if u.at.IsZero() {
			t.Error("a book has no receive time")
		}
	}
	if got := conn.conflated.Load(); got != 2 {
		t.Errorf("conflated = %d, want the 2 replaced BTC books", got)
	}
}

// Aster says frames are not guaranteed to arrive in order in a busy hour. An
// older one never replaces a newer, not even after the newer was taken.
func TestBookConnNeverReplacesANewerBookWithAnOlderOne(t *testing.T) {
	f := newFakeAster(t)
	conn := testBookConn(t, f)
	eventually(t, "dial", func() bool { return f.dial(0) != nil })
	d := f.dial(0)

	send := func(updateID, eventTime int64, bid string) {
		t.Helper()
		if err := d.send(frame("BTCUSDT", updateID, eventTime, bid, "200.0")); err != nil {
			t.Fatal(err)
		}
	}
	send(50, 2_000, "150.0")
	eventually(t, "the first", func() bool { return conn.messages.Load() == 1 })
	books, _ := conn.next()
	if len(books) != 1 || *books[0].book.Bid != 150.0 {
		t.Fatalf("took %v, want the 150 book", books)
	}

	send(49, 1_999, "140.0") // an older event, after the newer was taken
	send(50, 2_000, "141.0") // the same event again
	send(49, 2_000, "142.0") // the same time, an earlier update
	eventually(t, "the three", func() bool { return conn.outOfOrder.Load() == 3 })

	send(51, 2_000, "151.0") // the same time, a later update
	eventually(t, "the later update", func() bool { return conn.messages.Load() == 5 })
	books, _ = conn.next()
	if len(books) != 1 || *books[0].book.Bid != 151.0 {
		t.Errorf("took %v, want only the 151 book: the older frames must not have been kept", books)
	}
}

// A frame of a contract nobody asked for, and one that is not a book, are
// counted and kept out.
func TestBookConnLeavesOutWhatWasNotAskedFor(t *testing.T) {
	f := newFakeAster(t)
	conn := testBookConn(t, f)
	eventually(t, "dial", func() bool { return f.dial(0) != nil })
	d := f.dial(0)

	for _, msg := range []string{
		frame("DOGEUSDT", 1, 10, "0.1", "0.2"),
		`{"e":"bookTicker","u":2,"s":"BTCUSDT","b":"x","B":"1","a":"2","A":"1","E":11}`,
		`not json`,
		frame("BTCUSDT", 3, 12, "100.0", "101.0"),
	} {
		if err := d.send(msg); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the frames", func() bool {
		return conn.unknown.Load() == 1 && conn.malformed.Load() == 2 && conn.messages.Load() == 3
	})

	books, _ := conn.next()
	if len(books) != 1 || *books[0].book.Symbol != "BTC/USDT:USDT" {
		t.Errorf("took %v, want only the one valid BTC book", books)
	}
}

// A request the venue refuses ends the connection with its reason, so that
// wsfeed opens another, and a close ends it too. Aster refuses nothing it
// parses, so this is for the day it does.
func TestBookConnEndsOnARefusalAndOnAClose(t *testing.T) {
	t.Run("a refusal", func(t *testing.T) {
		f := newFakeAster(t)
		f.answer = func(id int) string { return `{"code":-1121,"msg":"Invalid symbol."}` }
		conn := testBookConn(t, f)
		_, err := conn.next()
		if err == nil || !strings.Contains(err.Error(), "-1121") {
			t.Errorf("next after a refusal = %v, want the venue's code", err)
		}
	})
	t.Run("a close", func(t *testing.T) {
		f := newFakeAster(t)
		conn := testBookConn(t, f)
		eventually(t, "dial", func() bool { return f.dial(0) != nil })
		f.dial(0).drop()
		if _, err := conn.next(); err == nil || !strings.Contains(err.Error(), "read book stream") {
			t.Errorf("next after a close = %v, want a read error", err)
		}
	})
	t.Run("no server", func(t *testing.T) {
		conn := newBookConn(discardLogger(), "ws://127.0.0.1:1", map[string]string{"BTC/USDT:USDT": "BTCUSDT"})
		conn.start()
		defer conn.close()
		if _, err := conn.next(); err == nil || !strings.Contains(err.Error(), "dial book stream") {
			t.Errorf("next with nothing to dial = %v, want a dial error", err)
		}
	})
}

// A connection is replaced before Aster closes it at 24 h, and says why.
func TestBookConnIsReplacedAtItsAge(t *testing.T) {
	f := newFakeAster(t)
	conn := newBookConn(discardLogger(), f.url(), map[string]string{"BTC/USDT:USDT": "BTCUSDT"})
	conn.lifetime = 50 * time.Millisecond
	conn.start()
	defer conn.close()

	if _, err := conn.next(); !errors.Is(err, errBookAge) {
		t.Errorf("next after the lifetime = %v, want errBookAge", err)
	}
}

func TestParseBookStampsTheEventTime(t *testing.T) {
	f := bookFrame{Symbol: "BTCUSDT", Bid: "100", Ask: "101", BidQty: "1.5", AskQty: "2", EventTime: 1_797_609_890_878, TxTime: 1_797_609_890_850}
	book, ok := f.parseBook("BTC/USDT:USDT", nil, false)
	if !ok || *book.Timestamp != 1_797_609_890_878 {
		t.Fatalf("book = %+v ok=%v, want the event time", book, ok)
	}
	f.EventTime = 0
	if book, _ = f.parseBook("BTC/USDT:USDT", nil, false); *book.Timestamp != 1_797_609_890_850 {
		t.Errorf("without an event time the book is stamped %d, want the transaction time", *book.Timestamp)
	}
	f.TxTime = 0
	if book, _ = f.parseBook("BTC/USDT:USDT", nil, false); book.Timestamp != nil {
		t.Errorf("a frame with no time is stamped %d, want none", *book.Timestamp)
	}
	// A side the venue sends empty is zero, which is its own, not a failure of parse.
	f.Bid = "0.0000"
	if book, ok = f.parseBook("BTC/USDT:USDT", nil, false); !ok || *book.Bid != 0 {
		t.Errorf("a zero bid = %+v ok=%v, want a book with bid 0", book, ok)
	}
	f.Ask = ""
	if _, ok = f.parseBook("BTC/USDT:USDT", nil, false); ok {
		t.Error("a frame with no ask parsed")
	}
}

func TestParseBookKeepsTheRawFrameForARecording(t *testing.T) {
	raw := []byte(frame("BTCUSDT", 7, 1_797_609_890_878, "100", "101"))
	var f bookFrame
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	book, ok := f.parseBook("BTC/USDT:USDT", raw, true)
	if !ok {
		t.Fatal("did not parse")
	}
	info, _ := book.Info.(map[string]any)
	if info["B"] != "2.5" || info["A"] != "3.5" || info["s"] != "BTCUSDT" {
		t.Errorf("info = %v, want the frame as the venue sent it", info)
	}
	if book.Datetime == nil || *book.Datetime != "2026-12-18T16:04:50.878Z" {
		t.Errorf("datetime = %v", book.Datetime)
	}
}
