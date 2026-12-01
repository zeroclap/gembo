package arbitrage

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

// The kinds of contract that reached opportunities on 2026-12-01 (issue #50),
// shaped as each venue reports them: Bybit PreLaunch, Binance PREMARKET and
// SETTLING, Gate is_pre_market, OKX pre_market. CCXT's active flag is false for
// the Bybit one only.
func preLaunch(m domain.Market) domain.Market {
	m.Active = false
	return withStatus(m, domain.TradingStatusPreMarket, "PreLaunch")
}

func venuePreMarket(m domain.Market, native string) domain.Market {
	return withStatus(m, domain.TradingStatusPreMarket, native)
}

func settling(m domain.Market) domain.Market {
	return withStatus(m, domain.TradingStatusNotTrading, "SETTLING")
}

// stateListings are one genuine pair on four venues and the contracts that must
// not make a pair. Funding rates and quotes are valid on every one of them, so
// nothing but the contract's state keeps them out.
func stateListings() []listing {
	const (
		btc     = "BTC/USDT:USDT"
		bp      = "BP/USDT:USDT"
		openai  = "OPENAI/USDT:USDT"
		mixed   = "MIXED/USDT:USDT"
		settled = "OLD/USDT:USDT"
		unknown = "NEW/USDT:USDT"
	)
	crypto := domain.AssetClassCrypto
	return []listing{
		// An ordinary contract on all four venues: six pairs.
		{makeMarketOf("bybit", btc, "BTCUSDT", crypto), "50000", "50001", "0.0001"},
		{makeMarketOf("binance", btc, "BTCUSDT", crypto), "50002", "50003", "0.0002"},
		{makeMarketOf("gate", btc, "BTC_USDT", crypto), "50001", "50002", "0.0003"},
		{makeMarketOf("okx", btc, "BTC-USDT-SWAP", crypto), "50003", "50004", "0.0004"},

		// Pre-market on all four, as BP is: Bybit's is inactive, the others are
		// "active" on their venues.
		{preLaunch(makeMarketOf("bybit", bp, "BPUSDT", crypto)), "0.80", "0.81", "0.0001"},
		{venuePreMarket(makeMarketOf("binance", bp, "BPUSDT", crypto), "TRADING"), "0.80", "0.81", "0.0002"},
		{venuePreMarket(makeMarketOf("gate", bp, "BP_USDT", crypto), "trading"), "0.80", "0.81", "0.0003"},
		{venuePreMarket(makeMarketOf("okx", bp, "BP-USDT-SWAP", crypto), "live"), "0.80", "0.81", "0.0004"},

		// OPENAI, with the 164% spread of the issue, between pre-market contracts.
		{venuePreMarket(makeMarketOf("okx", openai, "OPENAI-USDT-SWAP", crypto), "live"), "127.87", "127.92", "0.0001"},
		{venuePreMarket(makeMarketOf("bybit", openai, "OPENAIUSDT", crypto), "Trading"), "1304.71", "1305.96", "0.0002"},
		{venuePreMarket(makeMarketOf("binance", openai, "OPENAIUSDT", crypto), "TRADING"), "1286.81", "1287.57", "0.0003"},

		// A pre-market contract against two ordinary ones: only the ordinary pair.
		{venuePreMarket(makeMarketOf("okx", mixed, "MIXED-USDT-SWAP", crypto), "live"), "10.00", "10.01", "0.0001"},
		{makeMarketOf("binance", mixed, "MIXEDUSDT", crypto), "10.20", "10.21", "0.0002"},
		{makeMarketOf("gate", mixed, "MIXED_USDT", crypto), "10.22", "10.23", "0.0003"},

		// A contract that has stopped trading against an ordinary one.
		{settling(makeMarketOf("binance", settled, "OLDUSDT", crypto)), "1.00", "1.01", "0.0001"},
		{makeMarketOf("gate", settled, "OLD_USDT", crypto), "1.02", "1.03", "0.0002"},

		// A market with no state, as one stored before the field existed.
		{withStatus(makeMarketOf("bybit", unknown, "NEWUSDT", crypto), domain.TradingStatusUnknown, ""), "2.00", "2.01", "0.0001"},
		{makeMarketOf("okx", unknown, "NEW-USDT-SWAP", crypto), "2.02", "2.03", "0.0002"},
	}
}

func wantStatePairs() []string {
	want := []string{
		sortedKey("MIXED/USDT:USDT", "binance", "gate"),
	}
	for _, p := range [][2]string{
		{"binance", "bybit"}, {"binance", "gate"}, {"binance", "okx"},
		{"bybit", "gate"}, {"bybit", "okx"}, {"gate", "okx"},
	} {
		want = append(want, sortedKey("BTC/USDT:USDT", p[0], p[1]))
	}
	slices.Sort(want)
	return want
}

// No opportunity, funding or spread, has a leg on a pre-market, settling or
// unknown-state contract, and the ordinary pairs are still produced.
func TestRecompute_ContractsThatAreNotOrdinaryAreNotPaired(t *testing.T) {
	want := wantStatePairs()

	t.Run("funding", func(t *testing.T) {
		st := newMockStore()
		for _, l := range stateListings() {
			st.load(l)
		}
		if err := NewCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), allVenues); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		if got := sortedKeys(st.arbitrages); !slices.Equal(got, want) {
			t.Errorf("funding pairs = %v\nwant %v", got, want)
		}
	})

	t.Run("spread", func(t *testing.T) {
		st := newSpreadMockStore()
		for _, l := range stateListings() {
			st.load(l)
		}
		if err := NewSpreadCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), allVenues); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		if got := sortedKeys(st.spreads); !slices.Equal(got, want) {
			t.Errorf("spread pairs = %v\nwant %v", got, want)
		}
		// The 164% spreads of the issue must not reach a stored opportunity.
		for key, a := range st.spreads {
			if a.Spread.SpreadPct.Abs().GreaterThan(d("5")) {
				t.Errorf("%s: spread %s%% is not a plausible spread between one asset's quotes", key, a.Spread.SpreadPct)
			}
		}
	})
}

// Each kind of contract is excluded by itself, so that removing one of the rules
// cannot hide behind another: a pair of the same contract on two venues is
// produced when the contract is ordinary and not when it is not.
func TestRecompute_EachContractStateOnItsOwn(t *testing.T) {
	const sym = "X/USDT:USDT"
	crypto := domain.AssetClassCrypto
	tests := []struct {
		name     string
		a, b     domain.Market
		wantPair bool
	}{
		{"ordinary", makeMarketOf("bybit", sym, "XUSDT", crypto), makeMarketOf("gate", sym, "X_USDT", crypto), true},
		{"Bybit PreLaunch", preLaunch(makeMarketOf("bybit", sym, "XUSDT", crypto)), makeMarketOf("gate", sym, "X_USDT", crypto), false},
		{"Binance PREMARKET", venuePreMarket(makeMarketOf("binance", sym, "XUSDT", crypto), "TRADING"), makeMarketOf("gate", sym, "X_USDT", crypto), false},
		{"Gate is_pre_market", makeMarketOf("bybit", sym, "XUSDT", crypto), venuePreMarket(makeMarketOf("gate", sym, "X_USDT", crypto), "trading"), false},
		{"OKX pre_market", venuePreMarket(makeMarketOf("okx", sym, "X-USDT-SWAP", crypto), "live"), makeMarketOf("gate", sym, "X_USDT", crypto), false},
		{"Binance SETTLING", settling(makeMarketOf("binance", sym, "XUSDT", crypto)), makeMarketOf("gate", sym, "X_USDT", crypto), false},
		{"no state", withStatus(makeMarketOf("bybit", sym, "XUSDT", crypto), domain.TradingStatusUnknown, ""), makeMarketOf("gate", sym, "X_USDT", crypto), false},
	}
	for _, tt := range tests {
		l := []listing{
			{tt.a, "10.00", "10.01", "0.0001"},
			{tt.b, "10.02", "10.03", "0.0002"},
		}
		t.Run(tt.name+"/funding", func(t *testing.T) {
			st := newMockStore()
			for _, x := range l {
				st.load(x)
			}
			if err := NewCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), allVenues); err != nil {
				t.Fatalf("recompute: %v", err)
			}
			if got := len(st.arbitrages) == 1; got != tt.wantPair {
				t.Errorf("funding pair produced = %v, want %v (%d stored)", got, tt.wantPair, len(st.arbitrages))
			}
		})
		t.Run(tt.name+"/spread", func(t *testing.T) {
			st := newSpreadMockStore()
			for _, x := range l {
				st.load(x)
			}
			if err := NewSpreadCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), allVenues); err != nil {
				t.Fatalf("recompute: %v", err)
			}
			if got := len(st.spreads) == 1; got != tt.wantPair {
				t.Errorf("spread pair produced = %v, want %v (%d stored)", got, tt.wantPair, len(st.spreads))
			}
		})
	}
}

// The drops are counted per exchange and reason, so that an operator can see
// which venue's contracts a pair was lost to, and a venue is charged only for
// its own contracts.
func TestRecompute_LogsContractStateDropsPerExchangeAndReason(t *testing.T) {
	const (
		p1 = "P1/USDT:USDT"
		p2 = "P2/USDT:USDT"
	)
	crypto := domain.AssetClassCrypto
	listings := []listing{
		// P1 is pre-market on OKX, Gate and Binance: three pairs, two for each of them.
		{venuePreMarket(makeMarketOf("okx", p1, "P1-USDT-SWAP", crypto), "live"), "1.00", "1.01", "0.0001"},
		{venuePreMarket(makeMarketOf("gate", p1, "P1_USDT", crypto), "trading"), "1.00", "1.01", "0.0002"},
		{venuePreMarket(makeMarketOf("binance", p1, "P1USDT", crypto), "TRADING"), "1.00", "1.01", "0.0003"},
		// P2 is pre-market on OKX only: its pairs with Bybit and Gate are charged to OKX.
		{venuePreMarket(makeMarketOf("okx", p2, "P2-USDT-SWAP", crypto), "live"), "2.00", "2.01", "0.0001"},
		{makeMarketOf("bybit", p2, "P2USDT", crypto), "2.00", "2.01", "0.0002"},
		{makeMarketOf("gate", p2, "P2_USDT", crypto), "2.00", "2.01", "0.0003"},
		// A settling Binance contract against an ordinary one.
		{settling(makeMarketOf("binance", "OLD/USDT:USDT", "OLDUSDT", crypto)), "3.00", "3.01", "0.0001"},
		{makeMarketOf("bybit", "OLD/USDT:USDT", "OLDUSDT", crypto), "3.00", "3.01", "0.0002"},
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	st := newSpreadMockStore()
	for _, l := range listings {
		st.load(l)
	}
	if err := NewSpreadCalculator(st, logger).Recompute(context.Background(), allVenues); err != nil {
		t.Fatalf("recompute: %v", err)
	}

	out := buf.String()
	const msg = "dropped pairs with a contract that is not an ordinary trading one"
	for _, want := range []string{
		"calculator=spread exchange=binance reason=not_trading contracts=1 pairs=1",
		"calculator=spread exchange=binance reason=pre_market contracts=1 pairs=2",
		"calculator=spread exchange=gate reason=pre_market contracts=1 pairs=2",
		"calculator=spread exchange=okx reason=pre_market contracts=2 pairs=4",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	// One line per exchange and reason, and none for a venue whose contracts are
	// all ordinary.
	if n := strings.Count(out, msg); n != 4 {
		t.Errorf("logged %d state lines, want 4:\n%s", n, out)
	}
	if strings.Contains(out, "exchange=bybit reason=") {
		t.Errorf("Bybit's contracts are ordinary, but the log charges them:\n%s", out)
	}
	if strings.Contains(out, "without a verified instrument") {
		t.Errorf("a state drop was logged as an identity drop:\n%s", out)
	}
}

// A state failure on one venue's contract names that contract and why.
func TestIdentityRules_Tradable(t *testing.T) {
	rules := NewIdentityRules()
	crypto := domain.AssetClassCrypto
	tests := []struct {
		name       string
		m          domain.Market
		want       UnverifiedReason
		wantDetail []string
	}{
		{"trading", makeMarketOf("bybit", "X/USDT:USDT", "XUSDT", crypto), PairVerified, nil},
		{"pre-market", venuePreMarket(makeMarketOf("okx", "X/USDT:USDT", "X-USDT-SWAP", crypto), "live"), ReasonPreMarket,
			[]string{"okx X-USDT-SWAP", "pre-market", "venue status live"}},
		{"settling", settling(makeMarketOf("binance", "X/USDT:USDT", "XUSDT", crypto)), ReasonNotTrading,
			[]string{"binance XUSDT", "not trading", "venue status SETTLING"}},
		{"no state", withStatus(makeMarketOf("htx", "X/USDT:USDT", "", crypto), domain.TradingStatusUnknown, ""), ReasonUnknownStatus,
			[]string{"htx X/USDT:USDT", "no trading status"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, detail := rules.Tradable(tt.m)
			if got != tt.want {
				t.Fatalf("Tradable() = %q (%s), want %q", got, detail, tt.want)
			}
			if (got == PairVerified) != (detail == "") {
				t.Errorf("reason %q with detail %q: a rejection needs a detail and an accepted contract has none", got, detail)
			}
			for _, w := range tt.wantDetail {
				if !strings.Contains(detail, w) {
					t.Errorf("detail %q lacks %q", detail, w)
				}
			}
		})
	}
}
