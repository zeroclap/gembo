package replay

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

const (
	bybitFixtures = "../bybit/testdata/fixtures"
	btc           = "BTC/USDT:USDT"
	eth           = "ETH/USDT:USDT"
)

var _ base.Exchange = (*Client)(nil)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// copyFixtures copies the committed Bybit fixtures into a temp dir that a test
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
	// BTC ticker 1793896321221 is the newest timestamp in the committed set.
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

	btcTicker := c.tickerAt(btc, now)
	ethTicker := c.tickerAt(eth, now)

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

	tk := c.tickerAt(btc, now)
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

	if tk := c.tickerAt(btc, now); !tk.SourceTime.IsZero() {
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
