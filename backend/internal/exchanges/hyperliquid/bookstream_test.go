package hyperliquid

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base/venuetest"
)

func testBookConn(t *testing.T, f *fakeStream) *bookConn {
	t.Helper()
	conn := newBookConn(discardLogger(), f.url(), map[string]string{btc: "BTC", pepe: "kPEPE"})
	conn.pace = 0
	conn.start()
	t.Cleanup(conn.close)
	return conn
}

func openedDial(t *testing.T, f *fakeStream) *fakeDial {
	t.Helper()
	var d *fakeDial
	eventually(t, "the subscriptions", func() bool {
		d = f.dial(0)
		return d != nil && len(d.subscribed()) == 2
	})
	return d
}

func books(t *testing.T, conn *bookConn) map[string]bookUpdate {
	t.Helper()
	updates, err := conn.next()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bookUpdate{}
	for _, u := range updates {
		out[*u.book.Symbol] = u
	}
	return out
}

// Each contract is subscribed to by the venue's name of it, one request each.
func TestBookConnSubscribesToEachCoin(t *testing.T) {
	f := newFakeStream(t)
	testBookConn(t, f)

	if got := openedDial(t, f).subscribed(); !slices.Equal(got, []string{"BTC", "kPEPE"}) {
		t.Errorf("subscribed %v", got)
	}
}

// The newest book of each contract waits for the taker; an older block never
// replaces a newer one, and a coin that was not asked for is left out.
func TestBookConnKeepsTheNewestBookOfEachContract(t *testing.T) {
	f := newFakeStream(t)
	conn := testBookConn(t, f)
	d := openedDial(t, f)

	const at = int64(1_800_000_000_000)
	for _, s := range []string{
		bbo("BTC", at+2, "102", "103"),
		bbo("BTC", at+1, "1", "2"),     // older: dropped
		bbo("BTC", at+3, "104", "105"), // newer: replaces
		bbo("kPEPE", at, "0.011", "0.012"),
		bbo("ETH", at, "3000", "3001"), // not asked for
		`{"channel":"pong"}`,
		`{"channel":"bbo","data":"nonsense"}`,
		`nonsense`,
	} {
		if err := d.send(s); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the frames", func() bool { return conn.malformed.Load() == 2 })

	got := books(t, conn)
	if len(got) != 2 {
		t.Fatalf("books of %v, want BTC and kPEPE", got)
	}
	if b := got[btc].book; *b.Bid != 104 || *b.Ask != 105 || *b.Timestamp != at+3 {
		t.Errorf("BTC: bid %v ask %v at %v, want the newest", *b.Bid, *b.Ask, *b.Timestamp)
	}
	if conn.outOfOrder.Load() != 1 || conn.unknown.Load() != 1 {
		t.Errorf("out of order %d unknown %d, want 1 and 1", conn.outOfOrder.Load(), conn.unknown.Load())
	}
}

func TestBookConnPings(t *testing.T) {
	f := newFakeStream(t)
	conn := newBookConn(discardLogger(), f.url(), map[string]string{btc: "BTC"})
	conn.pace, conn.ping = 0, 10*time.Millisecond
	conn.start()
	t.Cleanup(conn.close)

	eventually(t, "two pings", func() bool {
		d := f.dial(0)
		return d != nil && d.pinged() >= 2
	})
}

// A refusal of one subscription leaves the others coming; any other refusal ends
// the connection, and so does the venue dropping it or a close.
func TestBookConnEndsOnARefusalADropAndAClose(t *testing.T) {
	t.Run("a refused subscription is kept", func(t *testing.T) {
		f := newFakeStream(t)
		conn := testBookConn(t, f)
		d := openedDial(t, f)
		for _, s := range []string{
			`{"channel":"error","data":"Invalid subscription {\"type\":\"bbo\",\"coin\":\"NOSUCH\"}"}`,
			`{"channel":"error","data":"Already subscribed: {}"}`,
			bbo("BTC", 1_800_000_000_000, "1", "2"),
		} {
			if err := d.send(s); err != nil {
				t.Fatal(err)
			}
		}
		if got := books(t, conn); len(got) != 1 {
			t.Errorf("books %v", got)
		}
		if conn.refused.Load() != 1 {
			t.Errorf("refused %d, want 1", conn.refused.Load())
		}
	})

	for name, end := range map[string]func(*bookConn, *fakeDial){
		"a refusal": func(_ *bookConn, d *fakeDial) { _ = d.send(`{"channel":"error","data":"Too many subscriptions"}`) },
		"a drop":    func(_ *bookConn, d *fakeDial) { d.drop() },
		"a close":   func(c *bookConn, _ *fakeDial) { c.close() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeStream(t)
			conn := testBookConn(t, f)
			end(conn, openedDial(t, f))
			if got, err := conn.next(); err == nil {
				t.Errorf("next = %v, nil; want an error", got)
			}
		})
	}
}

func TestParseBook(t *testing.T) {
	const raw = `{"coin":"BTC","time":1800000000000,"bbo":[{"px":"100","sz":"2.5","n":1},{"px":"101","sz":"3.5","n":1}]}`
	parse := func(t *testing.T, raw string, keep bool) (ccxt.Ticker, bool) {
		t.Helper()
		var d bboData
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatal(err)
		}
		return d.parseBook(btc, []byte(raw), keep)
	}

	got, ok := parse(t, raw, false)
	if !ok || *got.Bid != 100 || *got.Ask != 101 || *got.BidVolume != 2.5 || *got.AskVolume != 3.5 || *got.Timestamp != 1_800_000_000_000 || got.Info != nil {
		t.Errorf("book %+v ok %v", got, ok)
	}

	// An empty side is gone, not kept from before: price 0 and no size.
	got, ok = parse(t, `{"coin":"BTC","time":1,"bbo":[null,{"px":"101","sz":"3.5"}]}`, false)
	if !ok || *got.Bid != 0 || got.BidVolume != nil || *got.Ask != 101 {
		t.Errorf("empty bid: %+v ok %v", got, ok)
	}

	for name, raw := range map[string]string{
		"neither side": `{"coin":"BTC","time":1,"bbo":[null,null]}`,
		"one level":    `{"coin":"BTC","time":1,"bbo":[{"px":"1","sz":"1"}]}`,
		"no time":      `{"coin":"BTC","bbo":[{"px":"1","sz":"1"},{"px":"2","sz":"1"}]}`,
		"bad price":    `{"coin":"BTC","time":1,"bbo":[{"px":"x","sz":"1"},{"px":"2","sz":"1"}]}`,
		"zero price":   `{"coin":"BTC","time":1,"bbo":[{"px":"1","sz":"1"},{"px":"0","sz":"1"}]}`,
	} {
		if got, ok := parse(t, raw, false); ok {
			t.Errorf("%s: read %+v", name, got)
		}
	}

	// A recording keeps the frame, whose sizes the checks read as the venue's.
	kept, _ := parse(t, raw, true)
	mapped := mapBidAsk(kept, time.Now().UTC(), dec("1"))
	if err := venuetest.CheckTopOfBookSizes(exchangeID, kept, mapped, dec("1")); err != nil {
		t.Errorf("sizes of the kept frame: %v", err)
	}
	if kept.Datetime == nil || *kept.Datetime != "2027-01-15T08:00:00.000Z" {
		t.Errorf("datetime %v", kept.Datetime)
	}
}
