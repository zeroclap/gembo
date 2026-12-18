package venuetest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var cadenceT0 = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

// listedSlow is the venue that the tests list as slow, for the length of the test:
// no real venue is listed.
const listedSlow = "slowvenue"

// listSlow lists listedSlow as slow, as an adapter that reads a throttled
// aggregate stream would be, until the test ends.
func listSlow(t *testing.T) {
	t.Helper()
	slowQuoteVenues[listedSlow] = slowQuoteVenue{
		gap: 5 * time.Second,
		reason: "the adapter reads an aggregate !bookTicker stream, and the venue sends each symbol on it at " +
			"most once every 5 s",
	}
	t.Cleanup(func() { delete(slowQuoteVenues, listedSlow) })
}

// cadenceQuote is a ticker message of symbol with the bid and ask given, that the
// adapter received at cadenceT0+at.
func cadenceQuote(symbol string, bid, ask int64, at time.Duration) domain.Ticker {
	received := cadenceT0.Add(at)
	return domain.Ticker{
		ExchangeID: testExchange, Symbol: symbol,
		Bid: decimal.NewFromInt(bid), Ask: decimal.NewFromInt(ask),
		ReceivedAt: received, QuoteReceivedAt: received,
	}
}

// movingQuote is n messages of symbol, each gap after the one before, each with
// a bid one higher than the last: every message after the first is a change.
func movingQuote(symbol string, n int, gap time.Duration) []domain.Ticker {
	out := make([]domain.Ticker, 0, n)
	for i := range n {
		out = append(out, cadenceQuote(symbol, 100+int64(i), 200, time.Duration(i)*gap))
	}
	return out
}

func TestAFastVenuePasses(t *testing.T) {
	stream := movingQuote(CadenceSymbol, 50, 100*time.Millisecond)

	if err := CheckQuoteCadence("okx", CadenceSymbol, stream); err != nil {
		t.Fatal(err)
	}
	c := MeasureQuoteCadence(stream, CadenceSymbol)
	if c.Messages != 50 || c.Changes != 49 || c.Gaps != 48 || c.Fast != 100*time.Millisecond || c.Median != 100*time.Millisecond || c.Window != 4900*time.Millisecond {
		t.Fatalf("cadence = %+v, want 50 messages, 49 changes, 48 gaps of 100ms over 4.9 s", c)
	}
}

func TestAGapAtTheLimitPasses(t *testing.T) {
	if err := CheckQuoteCadence("okx", CadenceSymbol, movingQuote(CadenceSymbol, 10, MaxQuoteGap)); err != nil {
		t.Fatalf("a fast gap of exactly the limit failed: %v", err)
	}
}

func TestASlowVenueFailsAndSaysHowToListIt(t *testing.T) {
	stream := movingQuote(CadenceSymbol, 10, 2500*time.Millisecond)

	err := CheckQuoteCadence("okx", CadenceSymbol, stream)

	assertErrContains(t, err, "okx "+CadenceSymbol)
	assertErrContains(t, err, "fastest tenth")
	assertErrContains(t, err, "2.5s")
	assertErrContains(t, err, "limit of 1s")
	assertErrContains(t, err, "dead market")
	assertErrContains(t, err, "slowQuoteVenues")
	assertErrContains(t, err, "exchange-probe -cadence")
}

func TestASlowListedVenuePasses(t *testing.T) {
	listSlow(t)
	// An aggregate book stream that sends a symbol every 5 s.
	if err := CheckQuoteCadence(listedSlow, CadenceSymbol, movingQuote(CadenceSymbol, 7, 5*time.Second)); err != nil {
		t.Fatalf("a venue listed as slow, and slow: %v", err)
	}
}

func TestAFastListedVenueFailsSoTheListStaysTrue(t *testing.T) {
	listSlow(t)
	err := CheckQuoteCadence(listedSlow, CadenceSymbol, movingQuote(CadenceSymbol, 40, 150*time.Millisecond))

	assertErrContains(t, err, listedSlow+" "+CadenceSymbol)
	assertErrContains(t, err, "is 150ms")
	assertErrContains(t, err, "listed in slowQuoteVenues")
	assertErrContains(t, err, "remove it")
	// It says what the list claimed, so that whoever removes it can check.
	assertErrContains(t, err, "5s")
	assertErrContains(t, err, "!bookTicker")
}

func TestAStreamWithNoChangeFailsWithAMessageOfItsOwn(t *testing.T) {
	listSlow(t)
	// Fifty messages that repeat one quote: the venue is talking and nothing moved.
	still := make([]domain.Ticker, 0, 50)
	for i := range 50 {
		still = append(still, cadenceQuote(CadenceSymbol, 100, 101, time.Duration(i)*100*time.Millisecond))
	}

	for name, stream := range map[string][]domain.Ticker{
		"a quote that never moved": still,
		"no message at all":        nil,
		"another symbol only":      movingQuote("ETH/USDT:USDT", 20, 100*time.Millisecond),
		"one change":               {cadenceQuote(CadenceSymbol, 100, 101, 0), cadenceQuote(CadenceSymbol, 101, 101, time.Second)},
	} {
		for _, id := range []string{"okx", listedSlow} { // a listed venue is not excused from being measured
			err := CheckQuoteCadence(id, CadenceSymbol, stream)
			if err == nil {
				t.Errorf("%s, %s: passed with nothing to measure", id, name)
				continue
			}
			assertErrContains(t, err, "nothing to measure")
			assertErrContains(t, err, "a gap needs two changes")
			if strings.Contains(err.Error(), "limit of") {
				t.Errorf("%s, %s: %v: it should not talk of the limit when it measured nothing", id, name, err)
			}
		}
	}
}

func TestOnlyTheNamedSymbolIsTimed(t *testing.T) {
	// ETH moves every 100 ms, long after BTC has stopped, and BTC every 3 s: the
	// venue is slow for the contract that counts.
	eth := movingQuote("ETH/USDT:USDT", 100, 100*time.Millisecond)
	for i := range eth {
		eth[i].ReceivedAt = eth[i].ReceivedAt.Add(time.Minute)
		eth[i].QuoteReceivedAt = eth[i].ReceivedAt
	}
	stream := append(eth, movingQuote(CadenceSymbol, 6, 3*time.Second)...)

	err := CheckQuoteCadence("okx", CadenceSymbol, stream)

	assertErrContains(t, err, "is 3s")
	if c := MeasureQuoteCadence(stream, CadenceSymbol); c.Messages != 6 || c.Window != 15*time.Second {
		t.Fatalf("cadence = %+v, want only BTC's 6 messages over its own 15 s", c)
	}
}

// gapsOf is a stream of CadenceSymbol that changes after each of the gaps.
func gapsOf(gaps ...time.Duration) []domain.Ticker {
	out := []domain.Ticker{cadenceQuote(CadenceSymbol, 100, 200, 0)}
	at := time.Duration(0)
	for i, g := range gaps {
		at += g
		out = append(out, cadenceQuote(CadenceSymbol, 101+int64(i), 200, at))
	}
	return out
}

func TestAQuietMarketIsNotASlowChannel(t *testing.T) {
	// A fast channel in a calm half minute: BTC moves in a few bursts, so most
	// gaps are seconds long, and a few are tens of milliseconds. This is a
	// healthy venue: its median gap was over the limit in one window of eight
	// on a live Bybit, and one of five on OKX.
	quiet := gapsOf(60*time.Millisecond, 3*time.Second, 2*time.Second, 80*time.Millisecond, 4*time.Second,
		3*time.Second, 2500*time.Millisecond, 120*time.Millisecond, 3*time.Second, 2*time.Second, 5*time.Second)

	c := MeasureQuoteCadence(quiet, CadenceSymbol)
	if c.Median <= MaxQuoteGap {
		t.Fatalf("median = %s: the stream was meant to have one over the limit", c.Median)
	}
	if err := CheckQuoteCadence("okx", CadenceSymbol, quiet); err != nil {
		t.Fatalf("a fast channel in a quiet market failed: %v", err)
	}
}

func TestAThrottledChannelIsSlowWhateverTheMarketDoes(t *testing.T) {
	// A channel that sends a symbol once every 5 s cannot show two changes closer
	// than that, and a quote that did not move in a sample makes the gap 10 s.
	throttled := gapsOf(5*time.Second, 5*time.Second, 10*time.Second, 5*time.Second, 5*time.Second, 15*time.Second, 5*time.Second)

	err := CheckQuoteCadence("okx", CadenceSymbol, throttled)

	assertErrContains(t, err, "fastest tenth")
	assertErrContains(t, err, "5s")
	assertErrContains(t, err, "median 5s")
	// And it passes as the venue it is, listed.
	listSlow(t)
	if err := CheckQuoteCadence(listedSlow, CadenceSymbol, throttled); err != nil {
		t.Fatalf("a throttled channel of a listed venue failed: %v", err)
	}
}

func TestOnlyAMovedBidOrAskIsAChange(t *testing.T) {
	// The venue sends a message every 100 ms, repeating its quote, and moves it
	// every 4 s. Messages are fast; quotes are not.
	var stream []domain.Ticker
	for i := range 120 {
		at := time.Duration(i) * 100 * time.Millisecond
		stream = append(stream, cadenceQuote(CadenceSymbol, 100+int64(at/(4*time.Second)), 200, at))
	}

	c := MeasureQuoteCadence(stream, CadenceSymbol)
	if c.Messages != 120 || c.Changes != 2 || c.Gaps != 1 || c.Median != 4*time.Second || c.Fast != 4*time.Second {
		t.Fatalf("cadence = %+v, want 120 messages, 2 changes and one gap of 4 s", c)
	}
	// Messages every 100 ms, a quote that moved twice in 12 s: the channel is
	// quiet, not slow, but there is nothing in the window that shows it is fast.
	assertErrContains(t, CheckQuoteCadence("okx", CadenceSymbol, stream), "fastest tenth")
}

func TestAPriceOnlyMessageIsNotAQuote(t *testing.T) {
	// The rules are internal/pkg/quotecadence's: a price-only message is not a
	// quote, so it neither starts a gap nor ends one.
	stream := movingQuote(CadenceSymbol, 6, 200*time.Millisecond)
	priceOnly := domain.Ticker{ExchangeID: testExchange, Symbol: CadenceSymbol, Price: decimal.NewFromInt(100), ReceivedAt: cadenceT0.Add(30 * time.Second)}
	stream = append(stream, priceOnly)

	c := MeasureQuoteCadence(stream, CadenceSymbol)
	if c.Messages != 7 || c.Changes != 5 || c.Median != 200*time.Millisecond || c.Fast != 200*time.Millisecond {
		t.Fatalf("cadence = %+v, want 7 messages, 5 changes, median and fast gap 200ms", c)
	}
}

func TestTheCadenceIsReadOfTheBTCContractEveryTestSubscribesTo(t *testing.T) {
	if CadenceSymbol != Symbols[0] {
		t.Fatalf("CadenceSymbol = %s, Symbols[0] = %s: the tickers tests subscribe to Symbols, and the cadence is read of its first", CadenceSymbol, Symbols[0])
	}
}

func TestEverySlowVenueIsListedWithAGapOverTheLimitAndAReason(t *testing.T) {
	listSlow(t) // so that the rules are read of an entry even while no venue is listed
	for id, v := range slowQuoteVenues {
		if v.gap <= MaxQuoteGap {
			t.Errorf("%s is listed as slow with a gap of %s, which is within the limit of %s", id, v.gap, MaxQuoteGap)
		}
		if strings.TrimSpace(v.reason) == "" {
			t.Errorf("%s is listed as slow with no reason", id)
		}
		if id != strings.ToLower(id) {
			t.Errorf("%q is not a venue id as the registry spells it", id)
		}
	}
}

// Binance read an aggregate stream that sent a symbol once every 5 s, which listed
// it (issue #253). It reads a stream for each contract now (issue #267), and a
// quote that moves every 150 ms is what that is: the check must not excuse it.
func TestBinanceIsNotListedAsSlow(t *testing.T) {
	if _, ok := slowQuoteVenues["binance"]; ok {
		t.Fatal("binance is listed as slow: its adapter reads <symbol>@bookTicker, which is real time")
	}
	if err := CheckQuoteCadence("binance", CadenceSymbol, movingQuote(CadenceSymbol, 40, 150*time.Millisecond)); err != nil {
		t.Fatalf("a fast Binance failed: %v", err)
	}
	err := CheckQuoteCadence("binance", CadenceSymbol, movingQuote(CadenceSymbol, 7, 5*time.Second))
	assertErrContains(t, err, "binance "+CadenceSymbol)
	assertErrContains(t, err, "slowQuoteVenues")
}

func TestReadStreamTakesEverythingUntilTheWindowEnds(t *testing.T) {
	ch := make(chan domain.Ticker, 10)
	for _, tk := range movingQuote(CadenceSymbol, 3, time.Second) {
		ch <- tk
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	got := ReadStream(ctx, ch) // the channel stays open: only the window ends it

	if len(got) != 3 {
		t.Fatalf("read %d tickers, want the 3 sent", len(got))
	}
}

func TestReadStreamEndsWhenTheChannelCloses(t *testing.T) {
	got := ReadStream(context.Background(), feed(movingQuote(CadenceSymbol, 4, time.Second)...))

	if len(got) != 4 {
		t.Fatalf("read %d tickers, want 4", len(got))
	}
}

func TestReplayHoldsWhatWasReadAndCloses(t *testing.T) {
	stream := movingQuote(CadenceSymbol, 5, time.Second)

	var got []domain.Ticker
	for tk := range Replay(stream) { // ranging ends only because it is closed
		got = append(got, tk)
	}

	if len(got) != 5 || !got[0].ReceivedAt.Equal(stream[0].ReceivedAt) || !got[4].ReceivedAt.Equal(stream[4].ReceivedAt) {
		t.Fatalf("replayed %d tickers, want the 5 read, in order", len(got))
	}
}

func TestTheMergedChecksRunUnchangedOnAReplayedWindow(t *testing.T) {
	// The tickers tests read their whole window, then run what they ran on the
	// live channel on a replay of it.
	window := []domain.Ticker{
		merged(CadenceSymbol, 0, 99, 101, true),
		merged(CadenceSymbol, 100, 99, 101, true),
		merged(CadenceSymbol, 100, 99, 102, true),
		merged(CadenceSymbol, 100, 99, 103, true),
	}

	obs := ObserveMerged(context.Background(), Replay(window), []string{CadenceSymbol}, 3)

	if obs.Valid[CadenceSymbol] != 3 || obs.Partial[CadenceSymbol] != 1 || len(obs.Regressions) != 0 {
		t.Fatalf("observation = %+v, want 3 complete quotes after one partial, no regression", obs)
	}
}
