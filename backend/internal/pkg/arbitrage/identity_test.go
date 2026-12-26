package arbitrage

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// A contract as one venue lists it, with the quote it is trading at.
type listing struct {
	market   domain.Market
	bid, ask string
	rate     string // funding rate per 8h
}

// load puts one venue's contract into the store.
func (s *mockStore) load(l listing) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ex, sym := l.market.ExchangeID, l.market.Symbol
	s.markets[ex] = append(s.markets[ex], l.market)
	s.tickers[ex] = append(s.tickers[ex], makeTickerWithPrices(ex, sym, l.bid, l.ask, "1000000"))
	s.fundingRates[ex] = append(s.fundingRates[ex], makeFundingRate(ex, sym, l.rate, 8))
}

func sortedKeys(m map[string]domain.Arbitrage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// The venues of the issue's ON case (#29): the same ticker on all four, but On
// Semiconductor stock on Bybit and OKX and the Orochi Network coin on Binance
// and Gate. Prices are the baseline's: 71.25 against 0.1505.
func onListings() []listing {
	const sym = "ON/USDT:USDT"
	return []listing{
		{makeMarketOf("bybit", sym, "ONUSDT", domain.AssetClassTradFi), "71.20", "71.25", "0.0001"},
		{makeMarketOf("okx", sym, "ON-USDT-SWAP", domain.AssetClassTradFi), "71.28", "71.33", "0.0002"},
		{makeMarketOf("binance", sym, "ONUSDT", domain.AssetClassCrypto), "0.1503", "0.1505", "0.0003"},
		{makeMarketOf("gate", sym, "ON_USDT", domain.AssetClassCrypto), "0.1504", "0.1506", "0.0004"},
	}
}

var allVenues = []string{"binance", "bybit", "gate", "okx"}

// Same ticker on all four venues: only the two genuine pairs may produce an
// opportunity, for funding and for spread alike.
func TestRecompute_SameTickerDifferentAssets_PairsOnlyWithinClass(t *testing.T) {
	const sym = "ON/USDT:USDT"
	want := []string{
		sortedKey(sym, "binance", "gate"),
		sortedKey(sym, "bybit", "okx"),
	}
	slices.Sort(want)

	t.Run("funding", func(t *testing.T) {
		st := newMockStore()
		for _, l := range onListings() {
			st.load(l)
		}
		if err := NewCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), allVenues); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		if got := sortedKeys(st.arbitrages); !slices.Equal(got, want) {
			t.Errorf("funding pairs = %v, want %v", got, want)
		}
	})

	t.Run("spread", func(t *testing.T) {
		st := newSpreadMockStore()
		for _, l := range onListings() {
			st.load(l)
		}
		if err := NewSpreadCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), allVenues); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		if got := sortedKeys(st.spreads); !slices.Equal(got, want) {
			t.Errorf("spread pairs = %v, want %v", got, want)
		}
		// The 470x gap of the baseline must not reach any stored spread.
		for key, a := range st.spreads {
			if a.Spread.SpreadPct.Abs().GreaterThan(d("5")) {
				t.Errorf("%s: spread %s%% is not a plausible spread between one asset's quotes", key, a.Spread.SpreadPct)
			}
		}
	})
}

// EDGE has two coins that share a ticker, so the asset class cannot tell them
// apart: Gate's EDGE_USDT is Definitive, the others are edgeX. Only the deny
// list stops that pair, and the genuine edgeX pair is still produced.
func TestRecompute_SameClassCollision_StoppedByDenyList(t *testing.T) {
	const sym = "EDGE/USDT:USDT"
	listings := []listing{
		{makeMarketOf("gate", sym, "EDGE_USDT", domain.AssetClassCrypto), "0.5000", "0.5010", "0.0001"},
		{makeMarketOf("bybit", sym, "EDGEUSDT", domain.AssetClassCrypto), "1.2000", "1.2010", "0.0002"},
		{makeMarketOf("binance", sym, "EDGEUSDT", domain.AssetClassCrypto), "1.2005", "1.2015", "0.0003"},
	}
	want := []string{sortedKey(sym, "binance", "bybit")}

	t.Run("funding", func(t *testing.T) {
		st := newMockStore()
		for _, l := range listings {
			st.load(l)
		}
		if err := NewCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), allVenues); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		if got := sortedKeys(st.arbitrages); !slices.Equal(got, want) {
			t.Errorf("funding pairs = %v, want %v", got, want)
		}
	})

	t.Run("spread", func(t *testing.T) {
		st := newSpreadMockStore()
		for _, l := range listings {
			st.load(l)
		}
		if err := NewSpreadCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), allVenues); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		if got := sortedKeys(st.spreads); !slices.Equal(got, want) {
			t.Errorf("spread pairs = %v, want %v", got, want)
		}
	})

	t.Run("without the deny list the collision is paired", func(t *testing.T) {
		st := newSpreadMockStore()
		for _, l := range listings {
			st.load(l)
		}
		calc := NewSpreadCalculator(st, slog.New(slog.DiscardHandler), WithIdentityRules(IdentityRules{}))
		if err := calc.Recompute(context.Background(), allVenues); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		if len(st.spreads) != 3 {
			t.Errorf("got %d spread pairs, want all 3: this is the false opportunity the deny list exists to stop", len(st.spreads))
		}
	})
}

// A genuine pair on two venues, as the recorded markets describe it, still
// produces an opportunity.
func TestRecompute_GenuinePairIsStillProduced(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	listings := []listing{
		{makeMarketOf("bybit", sym, "BTCUSDT", domain.AssetClassCrypto), "61000.0", "61000.1", "0.0001"},
		{makeMarketOf("gate", sym, "BTC_USDT", domain.AssetClassCrypto), "61010.0", "61010.1", "0.0004"},
	}
	want := []string{sortedKey(sym, "bybit", "gate")}

	fst := newMockStore()
	sst := newSpreadMockStore()
	for _, l := range listings {
		fst.load(l)
		sst.load(l)
	}
	ctx := context.Background()
	if err := NewCalculator(fst, slog.New(slog.DiscardHandler)).Recompute(ctx, allVenues); err != nil {
		t.Fatalf("funding recompute: %v", err)
	}
	if err := NewSpreadCalculator(sst, slog.New(slog.DiscardHandler)).Recompute(ctx, allVenues); err != nil {
		t.Fatalf("spread recompute: %v", err)
	}
	if got := sortedKeys(fst.arbitrages); !slices.Equal(got, want) {
		t.Errorf("funding pairs = %v, want %v", got, want)
	}
	if got := sortedKeys(sst.spreads); !slices.Equal(got, want) {
		t.Errorf("spread pairs = %v, want %v", got, want)
	}

	// Both are written with the key and version of what they hold (issue #209).
	written := slices.Collect(maps.Values(fst.arbitrages))
	written = append(written, slices.Collect(maps.Values(sst.spreads))...)
	for _, a := range written {
		version, err := a.ContentVersion()
		if err != nil {
			t.Fatal(err)
		}
		if a.OfferKey == "" || a.OfferKey != a.Key() || a.Version != version {
			t.Errorf("%s: key %q version %q, want %q and %q", a.Type, a.OfferKey, a.Version, a.Key(), version)
		}
	}
}

// A venue that reports no class (HTX, for what it listed lately), or a market stored
// before the class was kept, is unverified and pairs with nothing.
func TestRecompute_UnknownAssetClassIsNotPaired(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	st := newSpreadMockStore()
	st.load(listing{makeMarketOf("bybit", sym, "BTCUSDT", domain.AssetClassCrypto), "61000.0", "61000.1", "0.0001"})
	st.load(listing{makeMarketOf("htx", sym, "", domain.AssetClassUnknown), "61005.0", "61005.1", "0.0002"})

	if err := NewSpreadCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), []string{"bybit", "htx"}); err != nil {
		t.Fatalf("recompute: %v", err)
	}
	if len(st.spreads) != 0 {
		t.Errorf("got %d spread pairs from a venue with no asset class, want none", len(st.spreads))
	}
}

func TestIdentityRules_Verify(t *testing.T) {
	const sym = "X/USDT:USDT"
	crypto := func(ex, id string) domain.Market { return makeMarketOf(ex, sym, id, domain.AssetClassCrypto) }
	tradfi := func(ex, id string) domain.Market { return makeMarketOf(ex, sym, id, domain.AssetClassTradFi) }
	preMarket := func(m domain.Market) domain.Market { return withStatus(m, domain.TradingStatusPreMarket, "pre") }
	notTrading := func(m domain.Market) domain.Market { return withStatus(m, domain.TradingStatusNotTrading, "SETTLING") }
	rules := NewIdentityRules(DeniedInstrument{ExchangeID: "gate", NativeID: "X_USDT", Reason: "tracks another asset"})

	tests := []struct {
		name string
		a, b domain.Market
		want UnverifiedReason
	}{
		{"same class", crypto("bybit", "XUSDT"), crypto("binance", "XUSDT"), PairVerified},
		{"same class, tradfi", tradfi("bybit", "XUSDT"), tradfi("okx", "X-USDT-SWAP"), PairVerified},
		{"different class", tradfi("bybit", "XUSDT"), crypto("binance", "XUSDT"), ReasonClassMismatch},
		{"unknown class on one side", crypto("bybit", "XUSDT"), makeMarketOf("htx", sym, "X", domain.AssetClassUnknown), ReasonUnknownClass},
		{"unknown class on both sides", makeMarketOf("htx", sym, "X", domain.AssetClassUnknown), makeMarketOf("aster", sym, "X", domain.AssetClassUnknown), ReasonUnknownClass},
		{"denied on the first side", crypto("gate", "X_USDT"), crypto("binance", "XUSDT"), ReasonDenied},
		{"denied on the second side", crypto("binance", "XUSDT"), crypto("gate", "X_USDT"), ReasonDenied},
		{"denial is for that venue's id only", crypto("bybit", "X_USDT"), crypto("binance", "XUSDT"), PairVerified},
		{"denial wins over a class mismatch", tradfi("gate", "X_USDT"), crypto("binance", "XUSDT"), ReasonDenied},

		// A contract's own state is checked first (issue #50).
		{"pre-market on the first side", preMarket(crypto("bybit", "XUSDT")), crypto("binance", "XUSDT"), ReasonPreMarket},
		{"pre-market on the second side", crypto("binance", "XUSDT"), preMarket(crypto("okx", "X-USDT-SWAP")), ReasonPreMarket},
		{"pre-market on both sides", preMarket(crypto("bybit", "XUSDT")), preMarket(crypto("gate", "XUSDT")), ReasonPreMarket},
		{"not trading", crypto("bybit", "XUSDT"), notTrading(crypto("binance", "XUSDT")), ReasonNotTrading},
		{"no state", withStatus(crypto("bybit", "XUSDT"), domain.TradingStatusUnknown, ""), crypto("binance", "XUSDT"), ReasonUnknownStatus},
		{"pre-market wins over denial", preMarket(crypto("gate", "X_USDT")), crypto("binance", "XUSDT"), ReasonPreMarket},
		{"not trading wins over a class mismatch", notTrading(tradfi("bybit", "XUSDT")), crypto("binance", "XUSDT"), ReasonNotTrading},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, detail := rules.Verify(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("Verify() = %q (%s), want %q", got, detail, tt.want)
			}
			if (got == PairVerified) != (detail == "") {
				t.Errorf("Verify() reason %q with detail %q: a rejection needs a detail and an accepted pair has none", got, detail)
			}
		})
	}
}

// Every default entry has to name an instrument and say why, so that a later
// reader can tell whether it still holds.
func TestDefaultIdentityRules_EntriesAreDocumented(t *testing.T) {
	seen := map[instrumentKey]bool{}
	for _, d := range defaultDenied {
		if d.ExchangeID == "" || d.NativeID == "" || d.Reason == "" {
			t.Errorf("incomplete deny list entry %+v", d)
		}
		key := instrumentKey{d.ExchangeID, d.NativeID}
		if seen[key] {
			t.Errorf("duplicate deny list entry %s %s", d.ExchangeID, d.NativeID)
		}
		seen[key] = true
	}
}

// Aster's AI is not OKX's: the same ticker, class and status, and 2.7 times apart
// (issue #243). The entry denies Aster's contract only, so that nothing else of
// Aster, and nothing of the venues it was compared with, is touched.
func TestDefaultIdentityRules_DeniesAsterAI(t *testing.T) {
	const sym = "AI/USDT:USDT"
	rules := DefaultIdentityRules()
	aster := makeMarketOf("aster", sym, "AIUSDT", domain.AssetClassCrypto)
	okx := makeMarketOf("okx", sym, "AI-USDT-SWAP", domain.AssetClassCrypto)
	for _, pair := range [][2]domain.Market{{aster, okx}, {okx, aster}} {
		if got, _ := rules.Verify(pair[0], pair[1]); got != ReasonDenied {
			t.Errorf("%s with %s: %q, want %q", pair[0].ExchangeID, pair[1].ExchangeID, got, ReasonDenied)
		}
	}
	other := makeMarketOf("aster", "BTC/USDT:USDT", "BTCUSDT", domain.AssetClassCrypto)
	peer := makeMarketOf("okx", "BTC/USDT:USDT", "BTC-USDT-SWAP", domain.AssetClassCrypto)
	if got, detail := rules.Verify(other, peer); got != PairVerified {
		t.Errorf("another Aster contract: %q (%s), want it verified", got, detail)
	}
}

// Rejected pairs are counted and logged, and a calculator that runs every couple
// of seconds does not repeat the line every time.
func TestRecompute_LogsUnverifiedPairsOncePerMinute(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	st := newSpreadMockStore()
	for _, l := range onListings() {
		st.load(l)
	}
	calc := NewSpreadCalculator(st, logger)

	for i := 0; i < 3; i++ {
		if err := calc.Recompute(context.Background(), allVenues); err != nil {
			t.Fatalf("recompute %d: %v", i, err)
		}
	}

	out := buf.String()
	if n := strings.Count(out, "dropped pairs without a verified instrument"); n != 1 {
		t.Fatalf("logged the rejections %d times in three recomputes, want once:\n%s", n, out)
	}
	for _, want := range []string{"reason=asset_class_mismatch", "pairs=4", "calculator=spread", "ON/USDT:USDT"} {
		if !strings.Contains(out, want) {
			t.Errorf("log line lacks %q:\n%s", want, out)
		}
	}
}

func TestIdentityReporter_Throttle(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	gate := newPairGate(NewIdentityRules())
	a := &exchangeData{markets: map[string]domain.Market{"X": makeMarketOf("htx", "X", "X", domain.AssetClassUnknown)}}
	b := &exchangeData{markets: map[string]domain.Market{"X": makeMarketOf("bybit", "X", "X", domain.AssetClassCrypto)}}
	gate.allow("X", "htx", "bybit", a, b)
	gate.allow("X", "htx", "bybit", a, &exchangeData{}) // no market on one side

	var rep identityReporter
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	count := func() int { return strings.Count(buf.String(), "dropped pairs without a verified instrument") }

	rep.report(gate, logger, "spread", t0)
	// One line per reason: unknown_asset_class and no_market.
	if got := count(); got != 2 {
		t.Fatalf("first report logged %d lines, want 2:\n%s", got, buf.String())
	}
	rep.report(gate, logger, "spread", t0.Add(identityLogEvery-time.Second))
	if got := count(); got != 2 {
		t.Errorf("a report inside the interval logged again: %d lines", got)
	}
	rep.report(gate, logger, "spread", t0.Add(identityLogEvery))
	if got := count(); got != 4 {
		t.Errorf("a report after the interval logged %d lines in all, want 4", got)
	}

	// Nothing rejected: nothing logged, and the interval is not consumed.
	buf.Reset()
	var quiet identityReporter
	quiet.report(newPairGate(NewIdentityRules()), logger, "spread", t0)
	if buf.Len() != 0 {
		t.Errorf("logged with nothing rejected: %s", buf.String())
	}
}
