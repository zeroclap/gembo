package replay

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

const (
	// bybitFixtures is a frozen copy of a Bybit recording, so tests may pin its
	// exact prices and timings. The recording under ../bybit/testdata/fixtures
	// changes with every `make test-integration`; do not read it here.
	bybitFixtures = "testdata/frozen"
	btc           = "BTC/USDT:USDT"
	eth           = "ETH/USDT:USDT"
)

var _ base.Exchange = (*Client)(nil)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// copyFixtures copies the frozen Bybit recording into a temp dir that a test
// can doctor freely.
func copyFixtures(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	for _, name := range []string{marketsFile, tickersFile, fundingFile} {
		b, err := os.ReadFile(filepath.Join(bybitFixtures, name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dst, name), b, 0o644); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
	}
	return dst
}

// rewrite decodes dir/name into a map of V, applies edit, and writes it back.
func rewrite[V any](t *testing.T, dir, name string, edit func(map[string]V)) {
	t.Helper()
	path := filepath.Join(dir, name)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	m := map[string]V{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	edit(m)
	b, err = json.Marshal(m)
	if err != nil {
		t.Fatalf("encode %s: %v", path, err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeMeta(t *testing.T, dir string, recordedAt time.Time) {
	t.Helper()
	b, err := json.Marshal(Meta{RecordedAt: recordedAt})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, metaFile), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// newState is the per-symbol merge state Tickers keeps for a venue with a
// separate book stream; a single-stream venue never touches it.
func newState() map[string]*domain.Ticker { return map[string]*domain.Ticker{} }

func fixedClock(now time.Time) Option { return WithClock(func() time.Time { return now }) }

func newClient(t *testing.T, dir string, opts ...Option) *Client {
	t.Helper()
	c, err := New(discard(), "bybit", dir, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestLoadFixturesDefaultsRecordedAtToNewestTimestamp(t *testing.T) {
	fx, err := LoadFixtures(bybitFixtures)
	if err != nil {
		t.Fatalf("LoadFixtures: %v", err)
	}
	// BTC ticker 1793896321221 is the newest timestamp in the frozen set.
	want := time.UnixMilli(1793896321221).UTC()
	if !fx.RecordedAt.Equal(want) {
		t.Fatalf("RecordedAt = %s, want %s", fx.RecordedAt, want)
	}
}

func TestLoadFixturesMetaOverridesRecordedAt(t *testing.T) {
	dir := copyFixtures(t)
	want := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	writeMeta(t, dir, want)

	fx, err := LoadFixtures(dir)
	if err != nil {
		t.Fatalf("LoadFixtures: %v", err)
	}
	if !fx.RecordedAt.Equal(want) {
		t.Fatalf("RecordedAt = %s, want %s", fx.RecordedAt, want)
	}
}

func TestLoadFixturesErrors(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		dir := copyFixtures(t)
		if err := os.Remove(filepath.Join(dir, tickersFile)); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFixtures(dir); err == nil {
			t.Fatal("want error for missing tickers.json")
		}
	})
	t.Run("malformed json", func(t *testing.T) {
		dir := copyFixtures(t)
		if err := os.WriteFile(filepath.Join(dir, fundingFile), []byte("{nope"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFixtures(dir); err == nil {
			t.Fatal("want error for malformed funding_rates.json")
		}
	})
	t.Run("malformed meta", func(t *testing.T) {
		dir := copyFixtures(t)
		if err := os.WriteFile(filepath.Join(dir, metaFile), []byte("{nope"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFixtures(dir); err == nil {
			t.Fatal("want error for malformed meta.json")
		}
	})
}

func TestMarketsMapsFixturesWithExchangeID(t *testing.T) {
	c := newClient(t, bybitFixtures)

	markets, err := c.Markets(context.Background())
	if err != nil {
		t.Fatalf("Markets: %v", err)
	}
	if len(markets) != 2 || markets[0].Symbol != btc || markets[1].Symbol != eth {
		t.Fatalf("markets = %+v, want [BTC, ETH] ordered by symbol", markets)
	}
	m := markets[0]
	if m.ExchangeID != "bybit" || m.MarketType != domain.MarketTypePerpetual {
		t.Errorf("exchange/type = %q/%q, want bybit/perpetual", m.ExchangeID, m.MarketType)
	}
	if !m.ContractSize.Equal(decimal.NewFromInt(1)) || !m.TakerFee.Equal(decimal.NewFromFloat(0.0006)) {
		t.Errorf("contract size/taker fee = %s/%s, want 1/0.0006", m.ContractSize, m.TakerFee)
	}
}

func TestTickerAgePreservedRelativeToRecordedAt(t *testing.T) {
	now := time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)
	c := newClient(t, bybitFixtures, fixedClock(now))

	btcTicker := c.tickerAt(newState(), btc, now)
	ethTicker := c.tickerAt(newState(), eth, now)

	// BTC is the newest recorded quote, so it replays at age zero.
	if age := btcTicker.SourceAge(now); age != 0 {
		t.Errorf("BTC age = %s, want 0", age)
	}
	// ETH was recorded 389 ms before BTC (…320832 vs …321221).
	if age := ethTicker.SourceAge(now); age != 389*time.Millisecond {
		t.Errorf("ETH age = %s, want 389ms", age)
	}
	if !btcTicker.Bid.Equal(decimal.NewFromFloat(76789.3)) || !btcTicker.Ask.Equal(decimal.NewFromFloat(76789.4)) {
		t.Errorf("BTC bid/ask = %s/%s, want recorded 76789.3/76789.4", btcTicker.Bid, btcTicker.Ask)
	}
	if !btcTicker.ReceivedAt.Equal(now) || btcTicker.ExchangeID != "bybit" {
		t.Errorf("received_at/exchange = %s/%q, want %s/bybit", btcTicker.ReceivedAt, btcTicker.ExchangeID, now)
	}
}

func TestStaleFeedViaRecordedAtLag(t *testing.T) {
	dir := copyFixtures(t)
	writeMeta(t, dir, time.UnixMilli(1793896321221).Add(5*time.Minute))
	now := time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)
	c := newClient(t, dir, fixedClock(now))

	tk := c.tickerAt(newState(), btc, now)
	if age := tk.SourceAge(now); age != 5*time.Minute {
		t.Fatalf("age = %s, want 5m", age)
	}
	if !tk.IsStale(now, domain.DefaultQualityPolicy()) {
		t.Fatal("ticker should be stale under the default policy")
	}
}

func TestFundingNextTimeKeepsLeadAndInterval(t *testing.T) {
	now := time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)
	c := newClient(t, bybitFixtures, fixedClock(now))

	fr := c.fundingAt(btc, now)

	// recorded: next funding 1793923200000, recorded_at 1793896321221.
	wantLead := time.Duration(1793923200000-1793896321221) * time.Millisecond
	if got := fr.NextFundingTime.Sub(now); got != wantLead {
		t.Errorf("next funding lead = %s, want %s", got, wantLead)
	}
	if fr.IntervalHours != 8 {
		t.Errorf("interval = %d, want 8", fr.IntervalHours)
	}
	if !fr.FetchedAt.Equal(now) {
		t.Errorf("fetched_at = %s, want %s", fr.FetchedAt, now)
	}
	// Recorded 1.801 s before the newest quote, so 1.801 s old at replay.
	if age := now.Sub(fr.SourceTime); age != 1801*time.Millisecond {
		t.Errorf("funding source age = %s, want 1.801s", age)
	}
}

// CCXT's Aster parser states the next settlement as NextFundingTimestamp and
// leaves FundingTimestamp empty (issue #243), and the mapper reads that one when
// it is the only one. It is moved with the clock like the other, so that a
// recording does not go stale when the settlement it holds has passed.
func TestFundingNextTimeOfARowThatStatesOnlyNextFundingKeepsItsLead(t *testing.T) {
	dir := copyFixtures(t)
	rewrite(t, dir, fundingFile, func(m map[string]ccxt.FundingRate) {
		f := m[btc]
		f.NextFundingTimestamp, f.FundingTimestamp = f.FundingTimestamp, nil
		m[btc] = f
	})
	// A clock years after the recording: a settlement that was copied as it was
	// recorded is long past.
	now := time.Date(2040, 1, 1, 12, 0, 0, 0, time.UTC)
	c := newClient(t, dir, fixedClock(now))

	fr := c.fundingAt(btc, now)

	// The same lead as TestFundingNextTimeKeepsLeadAndInterval, from the other field.
	wantLead := time.Duration(1793923200000-1793896321221) * time.Millisecond
	if got := fr.NextFundingTime.Sub(now); got != wantLead {
		t.Errorf("next funding lead = %s, want %s: the settlement was not moved with the clock", got, wantLead)
	}
}

// Where both are stated, the mapper reads FundingTimestamp and the other is the
// settlement after it (OKX): each keeps the lead it had, so the one read is
// still ahead and the one after it is still after.
func TestFundingKeepsTheLeadOfBothSettlementsItStates(t *testing.T) {
	dir := copyFixtures(t)
	rewrite(t, dir, fundingFile, func(m map[string]ccxt.FundingRate) {
		f := m[btc]
		after := *f.FundingTimestamp + float64((8 * time.Hour).Milliseconds())
		f.NextFundingTimestamp = &after
		m[btc] = f
	})
	now := time.Date(2040, 1, 1, 12, 0, 0, 0, time.UTC)
	c := newClient(t, dir, fixedClock(now))

	fr := c.fundingAt(btc, now)
	wantLead := time.Duration(1793923200000-1793896321221) * time.Millisecond
	if got := fr.NextFundingTime.Sub(now); got != wantLead {
		t.Errorf("next funding lead = %s, want %s (FundingTimestamp is the one read)", got, wantLead)
	}
	raw := c.fundingRaw(btc, now)
	if raw.NextFundingTimestamp == nil {
		t.Fatal("the settlement after it was dropped")
	}
	if gap := time.Duration(*raw.NextFundingTimestamp-*raw.FundingTimestamp) * time.Millisecond; gap != 8*time.Hour {
		t.Errorf("the settlement after it is %s after the one read, want 8h", gap)
	}
	if got := time.UnixMilli(int64(*raw.NextFundingTimestamp)); !got.After(now) {
		t.Errorf("the settlement after it = %s, not after now (%s): it was not moved with the clock", got, now)
	}
}

// What a recording replays as does not depend on the day it is replayed: for
// every committed recording, on a clock years after any of them, a funding row
// that states when it settles next still settles after now. A recording whose
// settlement is copied as it was recorded passes until that settlement has
// passed, and then every e2e of the venue fails with it (Aster, 2026-12-19).
func TestEveryCommittedRecordingReplaysItsNextSettlementAhead(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("..", "*", "testdata", "fixtures", "funding_rates.json"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no committed recording found (%v): the glob is wrong or the checkout is partial", err)
	}
	now := time.Date(2040, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, file := range dirs {
		dir := filepath.Dir(file)
		venue := filepath.Base(filepath.Dir(filepath.Dir(dir)))
		t.Run(venue, func(t *testing.T) {
			c, err := New(discard(), venue, dir, fixedClock(now))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			stated := 0
			for symbol := range c.fx.Funding {
				fr := c.fundingAt(symbol, now)
				if fr.NextFundingTime.IsZero() {
					continue // not stated: replayed as unknown, never guessed
				}
				stated++
				if !fr.NextFundingTime.After(now) {
					t.Fatalf("%s settles next at %s, not after now (%s): the recording's settlement time is replayed as recorded", symbol, fr.NextFundingTime, now)
				}
			}
			if stated == 0 {
				t.Errorf("%s: no funding row states when it settles, so this checks nothing", venue)
			}
		})
	}
}

func TestMissingTimestampStaysMissing(t *testing.T) {
	dir := copyFixtures(t)
	rewrite(t, dir, tickersFile, func(m map[string]ccxt.Ticker) {
		tk := m[btc]
		tk.Timestamp = nil
		m[btc] = tk
	})
	rewrite(t, dir, fundingFile, func(m map[string]ccxt.FundingRate) {
		f := m[btc]
		f.FundingTimestamp = nil
		f.Interval = nil
		m[btc] = f
	})
	now := time.Now().UTC()
	c := newClient(t, dir, fixedClock(now))

	if tk := c.tickerAt(newState(), btc, now); !tk.SourceTime.IsZero() {
		t.Errorf("source time = %s, want zero (missing)", tk.SourceTime)
	}
	fr := c.fundingAt(btc, now)
	if !fr.NextFundingTime.IsZero() || fr.IntervalHours != 0 {
		t.Errorf("funding next/interval = %s/%d, want zero/0 (unknown)", fr.NextFundingTime, fr.IntervalHours)
	}
}

func TestTickersEmitsRequestedSymbolsOnly(t *testing.T) {
	c := newClient(t, bybitFixtures, WithTickerInterval(5*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := c.Tickers(ctx, []string{btc, "DOGE/USDT:USDT"})
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}

	var sources []time.Time
	for len(sources) < 3 {
		select {
		case tk := <-ch:
			if tk.Symbol != btc {
				t.Fatalf("got %s, want only %s", tk.Symbol, btc)
			}
			sources = append(sources, tk.SourceTime)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for tickers")
		}
	}
	if !sources[1].After(sources[0]) || !sources[2].After(sources[1]) {
		t.Fatalf("source times must advance with every emission, got %v", sources)
	}
}

// A quote that never changes cannot show how long a change takes to be served, so
// a run can have the quote of named symbols move on every emission (issue #249).
// Nothing else changes, and a symbol that is not named is replayed as recorded.
func TestDriftMovesTheQuoteOfNamedSymbolsOnEveryEmission(t *testing.T) {
	c := newClient(t, bybitFixtures, WithTickerInterval(2*time.Millisecond), WithDrift(btc))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Tickers(ctx, []string{btc, eth})
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}

	var btcs, eths []domain.Ticker
	for len(btcs) < 6 || len(eths) < 6 {
		select {
		case tk := <-ch:
			if tk.Symbol == btc {
				btcs = append(btcs, tk)
			} else {
				eths = append(eths, tk)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for tickers")
		}
	}

	for i := 1; i < 6; i++ {
		if btcs[i].Bid.Equal(btcs[i-1].Bid) || btcs[i].Ask.Equal(btcs[i-1].Ask) {
			t.Errorf("BTC emission %d has the quote of the one before: %s/%s", i, btcs[i].Bid, btcs[i].Ask)
		}
		if !btcs[i].Bid.LessThan(btcs[i].Ask) {
			t.Errorf("BTC emission %d is crossed: %s/%s", i, btcs[i].Bid, btcs[i].Ask)
		}
		if !eths[i].Bid.Equal(eths[i-1].Bid) || !eths[i].Ask.Equal(eths[i-1].Ask) {
			t.Errorf("ETH is not named and changed between emissions %d and %d", i-1, i)
		}
	}
	// It is the recorded quote and the recorded quote moved by the width of the
	// book: one other value, so that a run is not left with a wandering price.
	if btcs[0].Bid.Equal(btcs[1].Bid) || !btcs[0].Bid.Equal(btcs[2].Bid) || !btcs[1].Bid.Equal(btcs[3].Bid) {
		t.Errorf("BTC bids = %s %s %s %s, want two values taking turns", btcs[0].Bid, btcs[1].Bid, btcs[2].Bid, btcs[3].Bid)
	}
}

func TestTickersErrorsWithoutAnyFixtureForRequest(t *testing.T) {
	c := newClient(t, bybitFixtures)
	if _, err := c.Tickers(context.Background(), []string{"DOGE/USDT:USDT"}); err == nil {
		t.Fatal("want error when no requested symbol has a fixture")
	}
}

func TestMissingBTCFixtureIsAbsentEverywhere(t *testing.T) {
	dir := copyFixtures(t)
	rewrite(t, dir, marketsFile, func(m map[string]ccxt.MarketInterface) { delete(m, btc) })
	rewrite(t, dir, tickersFile, func(m map[string]ccxt.Ticker) { delete(m, btc) })
	rewrite(t, dir, fundingFile, func(m map[string]ccxt.FundingRate) { delete(m, btc) })
	c := newClient(t, dir, WithTickerInterval(5*time.Millisecond), WithFundingInterval(5*time.Millisecond))

	markets, _ := c.Markets(context.Background())
	if len(markets) != 1 || markets[0].Symbol != eth {
		t.Fatalf("markets = %+v, want only ETH", markets)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tickers, err := c.Tickers(ctx, []string{btc, eth})
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}
	if tk := <-tickers; tk.Symbol != eth {
		t.Fatalf("ticker symbol = %s, want %s", tk.Symbol, eth)
	}
	rates, err := c.FundingRates(ctx)
	if err != nil {
		t.Fatalf("FundingRates: %v", err)
	}
	if fr := <-rates; fr.Symbol != eth {
		t.Fatalf("funding symbol = %s, want %s", fr.Symbol, eth)
	}
}

func TestFundingRatesReEmitted(t *testing.T) {
	c := newClient(t, bybitFixtures, WithFundingInterval(5*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := c.FundingRates(ctx)
	if err != nil {
		t.Fatalf("FundingRates: %v", err)
	}
	seen := map[string]int{}
	deadline := time.After(5 * time.Second)
	for seen[btc] < 2 || seen[eth] < 2 {
		select {
		case fr := <-ch:
			seen[fr.Symbol]++
		case <-deadline:
			t.Fatalf("timed out; saw %v", seen)
		}
	}
}

func TestChannelsCloseOnCancel(t *testing.T) {
	c := newClient(t, bybitFixtures, WithTickerInterval(time.Millisecond), WithFundingInterval(time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())

	tickers, err := c.Tickers(ctx, []string{btc})
	if err != nil {
		t.Fatal(err)
	}
	rates, err := c.FundingRates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()

	drain := func(name string, ok func() bool) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for ok() {
			select {
			case <-deadline:
				t.Fatalf("%s channel not closed after cancel", name)
			default:
			}
		}
	}
	drain("tickers", func() bool { _, open := <-tickers; return open })
	drain("funding", func() bool { _, open := <-rates; return open })

	runCtx, runCancel := context.WithCancel(context.Background())
	runCancel()
	if err := c.Run(runCtx); err == nil {
		t.Fatal("Run should return the context error")
	}
}

// ---- venues with a separate book stream (issue #27) -----------------------

func i64(v int64) *int64     { return &v }
func f64(v float64) *float64 { return &v }
func str(v string) *string   { return &v }
func writeJSON(t *testing.T, dir, name string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Timestamps of the synthetic two-stream recording below: the price stream was
// 700 ms older than the book stream, which is the newest thing recorded.
const (
	bookMillis  = int64(1_800_000_000_000)
	priceMillis = bookMillis - 700
)

// twoStreamFixtures writes a small recording of a venue like Binance or Gate,
// whose price stream (tickers.json) has no top of book and whose book stream
// (bids_asks.json) has no last price. The data is synthetic test input for the
// merge, not an exchange recording.
func twoStreamFixtures(t *testing.T) string {
	t.Helper()
	dir := copyFixtures(t) // markets and funding are not what these tests are about
	writeJSON(t, dir, tickersFile, map[string]ccxt.Ticker{
		btc: {Symbol: str(btc), Timestamp: i64(priceMillis), Last: f64(100.5)},
		eth: {Symbol: str(eth), Timestamp: i64(priceMillis), Last: f64(10.5)},
	})
	writeJSON(t, dir, bidsAsksFile, map[string]ccxt.Ticker{
		btc: {Symbol: str(btc), Timestamp: i64(bookMillis), Bid: f64(100), Ask: f64(101)},
		eth: {Symbol: str(eth), Timestamp: i64(bookMillis), Bid: f64(10), Ask: f64(11)},
	})
	return dir
}

func TestTwoStreamMergesPriceAndBookLikeTheAdapters(t *testing.T) {
	dir := twoStreamFixtures(t)
	now := time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)
	c := newClient(t, dir, fixedClock(now))

	// recorded_at is the newest timestamp across both files, the book's.
	if want := time.UnixMilli(bookMillis).UTC(); !c.fx.RecordedAt.Equal(want) {
		t.Fatalf("RecordedAt = %s, want %s (newest of tickers.json and bids_asks.json)", c.fx.RecordedAt, want)
	}

	tk := c.tickerAt(newState(), btc, now)
	if !tk.Price.Equal(decimal.NewFromFloat(100.5)) {
		t.Errorf("price = %s, want 100.5 from the price stream", tk.Price)
	}
	if !tk.Bid.Equal(decimal.NewFromInt(100)) || !tk.Ask.Equal(decimal.NewFromInt(101)) {
		t.Errorf("bid/ask = %s/%s, want 100/101 from the book stream", tk.Bid, tk.Ask)
	}
	// The quote's source time is the book's (the newest recording, age 0), not
	// the 700 ms older price stream's: the merge ties it to the held bid/ask.
	if age := tk.SourceAge(now); age != 0 {
		t.Errorf("source age = %s, want 0 (the book stream's)", age)
	}
	if tk.ExchangeID != "bybit" || !tk.ReceivedAt.Equal(now) {
		t.Errorf("exchange/received_at = %q/%s", tk.ExchangeID, tk.ReceivedAt)
	}
}

func TestTwoStreamNeverEmitsAPartialQuote(t *testing.T) {
	// A live adapter can emit price-only or book-only state before its second
	// stream delivers. Replay must not: the e2e reads whatever was stored last,
	// and a recording of a healthy exchange has no zero quotes in it.
	c := newClient(t, twoStreamFixtures(t), WithTickerInterval(2*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Tickers(ctx, []string{btc, eth})
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}
	for i := 0; i < 10; i++ {
		select {
		case tk := <-ch:
			if !tk.Price.IsPositive() || !tk.Bid.IsPositive() || !tk.Ask.IsPositive() || tk.SourceTime.IsZero() {
				t.Fatalf("emission %d is a partial quote: %+v", i, tk)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for tickers")
		}
	}
}

func TestTwoStreamStaleFeedViaRecordedAtLag(t *testing.T) {
	dir := twoStreamFixtures(t)
	writeMeta(t, dir, time.UnixMilli(bookMillis).Add(5*time.Minute))
	now := time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)
	c := newClient(t, dir, fixedClock(now))

	tk := c.tickerAt(newState(), btc, now)
	if age := tk.SourceAge(now); age != 5*time.Minute {
		t.Fatalf("age = %s, want 5m", age)
	}
	if !tk.IsStale(now, domain.DefaultQualityPolicy()) {
		t.Fatal("a feed whose book is five minutes old must be stale")
	}
}

func TestTwoStreamMissingBookTimestampStaysMissing(t *testing.T) {
	dir := twoStreamFixtures(t)
	rewrite(t, dir, bidsAsksFile, func(m map[string]ccxt.Ticker) {
		b := m[btc]
		b.Timestamp = nil
		m[btc] = b
	})
	now := time.Now().UTC()
	c := newClient(t, dir, fixedClock(now))

	if tk := c.tickerAt(newState(), btc, now); !tk.SourceTime.IsZero() {
		t.Errorf("source time = %s, want zero: the price stream's timestamp must not stand in for the book's", tk.SourceTime)
	}
}

func TestTwoStreamZeroBidStaysZero(t *testing.T) {
	dir := twoStreamFixtures(t)
	rewrite(t, dir, bidsAsksFile, func(m map[string]ccxt.Ticker) {
		b := m[btc]
		b.Bid = f64(0)
		m[btc] = b
	})
	now := time.Now().UTC()
	c := newClient(t, dir, fixedClock(now))

	if tk := c.tickerAt(newState(), btc, now); !tk.Bid.IsZero() {
		t.Errorf("bid = %s, want the doctored 0 to reach the store", tk.Bid)
	}
}

func TestLoadFixturesBidsAsksMustCoverTheSameSymbols(t *testing.T) {
	t.Run("ticker without a book", func(t *testing.T) {
		dir := twoStreamFixtures(t)
		rewrite(t, dir, bidsAsksFile, func(m map[string]ccxt.Ticker) { delete(m, btc) })
		_, err := LoadFixtures(dir)
		if err == nil || !strings.Contains(err.Error(), btc) {
			t.Fatalf("err = %v, want an error naming %s", err, btc)
		}
	})
	t.Run("book without a ticker", func(t *testing.T) {
		dir := twoStreamFixtures(t)
		rewrite(t, dir, tickersFile, func(m map[string]ccxt.Ticker) { delete(m, eth) })
		_, err := LoadFixtures(dir)
		if err == nil || !strings.Contains(err.Error(), eth) {
			t.Fatalf("err = %v, want an error naming %s", err, eth)
		}
	})
	t.Run("malformed bids_asks.json", func(t *testing.T) {
		dir := twoStreamFixtures(t)
		if err := os.WriteFile(filepath.Join(dir, bidsAsksFile), []byte("{nope"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFixtures(dir); err == nil {
			t.Fatal("want error for malformed bids_asks.json")
		}
	})
}

func TestSingleStreamVenueIsUnchangedByTheMergePath(t *testing.T) {
	fx, err := LoadFixtures(bybitFixtures)
	if err != nil {
		t.Fatalf("LoadFixtures: %v", err)
	}
	if fx.BidsAsks != nil {
		t.Fatalf("Bybit has one ticker stream; BidsAsks = %v, want nil", fx.BidsAsks)
	}
}
