package quotecadence

import (
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var t0 = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

const btc = "BTC/USDT:USDT"

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// quote is a message that brought a quote: the venue stamped it age before the
// adapter received it at t0+at.
func quote(symbol, bid, ask string, at, age time.Duration) domain.Ticker {
	received := t0.Add(at)
	return domain.Ticker{
		ExchangeID: "okx", Symbol: symbol, Bid: dec(bid), Ask: dec(ask),
		SourceTime: received.Add(-age), ReceivedAt: received, QuoteReceivedAt: received,
	}
}

func TestGapsAreBetweenChangesNotBetweenMessages(t *testing.T) {
	c := New()
	for _, m := range []domain.Ticker{
		quote(btc, "100", "101", 0, 0),                      // joins: remembered, not a change
		quote(btc, "100", "101", 100*time.Millisecond, 0),   // the same quote again
		quote(btc, "100.5", "101", 300*time.Millisecond, 0), // change 1: no gap before it
		quote(btc, "100.5", "101", 400*time.Millisecond, 0), // repeated
		quote(btc, "100.5", "101.5", time.Second, 0),        // change 2, 700 ms after 1
		quote(btc, "100.5", "101.6", 1100*time.Millisecond, 0),
	} {
		c.Observe(m)
	}

	tr := c.Track(btc)
	if tr.Messages != 6 || tr.Changes != 3 {
		t.Fatalf("messages = %d, changes = %d, want 6 and 3", tr.Messages, tr.Changes)
	}
	if want := []time.Duration{700 * time.Millisecond, 100 * time.Millisecond}; !slices.Equal(tr.Gaps, want) {
		t.Fatalf("gaps = %v, want %v: between changes, not between messages", tr.Gaps, want)
	}
}

func TestASizeOrAPriceOnlyMessageIsNotAChange(t *testing.T) {
	c := New()
	c.Observe(quote(btc, "100", "101", 0, 0))
	sized := quote(btc, "100", "101", 100*time.Millisecond, 0)
	sized.BidQty = decimal.NewNullDecimal(dec("7")) // another size at the same price
	c.Observe(sized)
	c.Observe(domain.Ticker{ExchangeID: "okx", Symbol: btc, Price: dec("100.4"), ReceivedAt: t0.Add(200 * time.Millisecond)}) // no book

	tr := c.Track(btc)
	if tr.Messages != 3 || tr.Changes != 0 || len(tr.Gaps) != 0 {
		t.Fatalf("track = %+v, want 3 messages, no change, no gap", tr)
	}
}

func TestAPriceUpdateBeforeTheFirstQuoteIsNotABaseline(t *testing.T) {
	c := New()
	c.Observe(domain.Ticker{ExchangeID: "gate", Symbol: btc, Price: dec("100"), ReceivedAt: t0})
	c.Observe(quote(btc, "100", "101", 100*time.Millisecond, 0)) // the first quote: remembered
	c.Observe(quote(btc, "100", "102", 200*time.Millisecond, 0)) // the first change

	if tr := c.Track(btc); tr.Messages != 3 || tr.Changes != 1 {
		t.Fatalf("track = %+v, want 3 messages and 1 change", tr)
	}
}

func TestAgeCountsOnlyAMessageThatBroughtItsQuote(t *testing.T) {
	c := New()
	c.Observe(quote(btc, "100", "101", 0, 40*time.Millisecond))
	c.Observe(quote(btc, "100", "102", time.Second, 120*time.Millisecond))
	repeated := quote(btc, "100", "102", 2*time.Second, 4*time.Second) // a price update repeating an old quote
	repeated.QuoteReceivedAt = t0.Add(time.Second)
	c.Observe(repeated)
	noSource := quote(btc, "100", "103", 3*time.Second, 0)
	noSource.SourceTime = time.Time{}
	c.Observe(noSource)

	want := []time.Duration{40 * time.Millisecond, 120 * time.Millisecond}
	if tr := c.Track(btc); !slices.Equal(tr.Ages, want) || tr.Messages != 4 || tr.Changes != 2 {
		t.Fatalf("track = %+v, want ages %v, 4 messages and 2 changes", tr, want)
	}
}

func TestAMessageWithNoReceiptTimeIsStampedWhenItIsRead(t *testing.T) {
	c := New()
	clock := t0
	c.Now = func() time.Time { clock = clock.Add(250 * time.Millisecond); return clock }
	for _, ask := range []string{"101", "102", "103"} {
		m := quote(btc, "100", ask, 0, 0)
		m.ReceivedAt, m.QuoteReceivedAt = time.Time{}, time.Time{}
		c.Observe(m)
	}

	tr := c.Track(btc)
	if tr.Changes != 2 || !slices.Equal(tr.Gaps, []time.Duration{250 * time.Millisecond}) || len(tr.Ages) != 0 {
		t.Fatalf("track = %+v, want 2 changes, one gap of 250ms and no age", tr)
	}
}

func TestSymbolsAreInOrderAndAnUnseenOneHasNoTrack(t *testing.T) {
	c := New()
	c.Observe(quote("SOL/USDT:USDT", "1", "2", 0, 0))
	c.Observe(quote(btc, "1", "2", 0, 0))
	c.Observe(quote("ETH/USDT:USDT", "1", "2", 0, 0))

	if got, want := c.Symbols(), []string{btc, "ETH/USDT:USDT", "SOL/USDT:USDT"}; !slices.Equal(got, want) {
		t.Fatalf("symbols = %v, want %v", got, want)
	}
	if c.Track("XRP/USDT:USDT") != nil {
		t.Fatal("a symbol that sent nothing has a track")
	}
}

func TestPercentileIsNearestRankAndLeavesItsInputAlone(t *testing.T) {
	ds := []time.Duration{50, 10, 40, 20, 30, 60, 80, 70, 100, 90}
	original := slices.Clone(ds)

	for p, want := range map[float64]time.Duration{0.5: 50, 0.95: 100, 1: 100, 0.1: 10, 0: 10} {
		if got := Percentile(ds, p); got != want {
			t.Errorf("Percentile(p=%v) = %v, want %v", p, got, want)
		}
	}
	if !slices.Equal(ds, original) {
		t.Fatalf("input changed to %v", ds)
	}
	// Of an even count the median is the lower of the middle two, as the probe's
	// gap p50 has always been.
	if got := Percentile([]time.Duration{1, 2, 3, 4}, 0.5); got != 2 {
		t.Fatalf("median of 1,2,3,4 = %v, want 2", got)
	}
	if got := Percentile([]time.Duration{7}, 0.95); got != 7 {
		t.Fatalf("p95 of one value = %v, want 7", got)
	}
}
