package api

// The gembo commands that read the market data, ask what a trade would make and
// check the edge at open (issues #134, #135 and #136), run as the built CLI
// against the real handlers. See gembocli_contract_test.go for why.

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// marketDataStore is mockStore with what the market data and simulate routes
// read, where mockStore answers with nothing.
type marketDataStore struct {
	*mockStore
	fundingRates []domain.FundingRate
}

func (s *marketDataStore) ListMarkets(_ context.Context, exchangeID string) ([]domain.Market, error) {
	var out []domain.Market
	for _, m := range s.markets {
		if m.ExchangeID == exchangeID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *marketDataStore) ListTickers(_ context.Context, exchangeID string) ([]domain.Ticker, error) {
	var out []domain.Ticker
	for _, tk := range s.tickers {
		if tk.ExchangeID == exchangeID {
			out = append(out, tk)
		}
	}
	return out, nil
}

func (s *marketDataStore) ListFundingRates(_ context.Context, exchangeID string) ([]domain.FundingRate, error) {
	var out []domain.FundingRate
	for _, f := range s.fundingRates {
		if f.ExchangeID == exchangeID {
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *marketDataStore) GetFundingRate(ctx context.Context, exchangeID, symbol string) (*domain.FundingRate, error) {
	rates, err := s.ListFundingRates(ctx, exchangeID)
	if i := slices.IndexFunc(rates, func(f domain.FundingRate) bool { return f.Symbol == symbol }); i >= 0 {
		return &rates[i], err
	}
	return nil, err
}

// GetArbitrage finds an opportunity as the Redis store does: by its two
// exchanges, in either order.
func (s *marketDataStore) GetArbitrage(_ context.Context, kind domain.ArbitrageType, symbol, a, b string) (*domain.Arbitrage, error) {
	for _, arb := range s.arbitrages {
		if arb.Type == kind && arb.Symbol == symbol &&
			((arb.ExchangeA == a && arb.ExchangeB == b) || (arb.ExchangeA == b && arb.ExchangeB == a)) {
			return &arb, nil
		}
	}
	return nil, nil
}

// marketDataHandler serves st for bybit and okx.
func marketDataHandler(st *marketDataStore) *Handler {
	h := newTestHandler(newMockPositionStore(), st.mockStore)
	h.store = st
	reg := base.NewRegistry()
	reg.Register(&mockExchange{id: "bybit"})
	reg.Register(&mockExchange{id: "okx"})
	h.registry = reg
	return h
}

func TestGemboCLIMarketDataAgainstTheRealRoutes(t *testing.T) {
	now := time.Now().UTC()
	market := func(symbol string, status domain.TradingStatus) domain.Market {
		return domain.Market{
			ExchangeID: "bybit", Symbol: symbol, SettleAsset: "USDT", TradingStatus: status,
			TakerFee: dec("0.00055"), MakerFee: dec("0.0002"), ContractSize: dec("1"),
			MinAmount: dec("0.001"), AmountStep: dec("0.001"), MinNotional: dec("5"), UpdatedAt: now,
		}
	}
	ticker := func(exchange, bid, ask string, age time.Duration) domain.Ticker {
		return domain.Ticker{
			ExchangeID: exchange, Symbol: sizedBTC, Price: dec(ask), Bid: dec(bid), Ask: dec(ask),
			High24h: dec("62000"), Low24h: dec("59000"), Volume24h: dec("1234.5"),
			Change24h:  decimal.NewNullDecimal(dec("1.5")),
			BidQty:     decimal.NewNullDecimal(dec("6.6055")),
			SourceTime: now.Add(-age), QuoteReceivedAt: now.Add(-age),
		}
	}
	rate := func(exchange, value string, age time.Duration) domain.FundingRate {
		return domain.FundingRate{
			ExchangeID: exchange, Symbol: sizedBTC, Rate: dec(value), IntervalHours: 8, NextFundingTime: now.Add(3 * time.Hour),
			MarkPrice: dec("61000.3"), IndexPrice: dec("60999.7"), UpdatedAt: now.Add(-age), FetchedAt: now.Add(-age),
		}
	}
	st := &marketDataStore{
		mockStore: &mockStore{
			markets: map[string]domain.Market{
				marketKey("bybit", sizedBTC):        market(sizedBTC, domain.TradingStatusTrading),
				marketKey("bybit", "NEW/USDT:USDT"): market("NEW/USDT:USDT", "pre_market"),
			},
			tickers: map[string]domain.Ticker{
				marketKey("bybit", sizedBTC): ticker("bybit", "61000.1", "61000.5", time.Second),
				marketKey("okx", sizedBTC):   ticker("okx", "61020", "61020.4", time.Minute),
			},
		},
		fundingRates: []domain.FundingRate{rate("bybit", "0.0001", 5*time.Second), rate("okx", "0.0003", 10*time.Minute)},
	}
	cli := gembo(t, marketDataHandler(st))

	t.Run("exchanges", func(t *testing.T) {
		cli("exchanges").want(t, 0, "bybit\nokx\n")
	})

	t.Run("markets", func(t *testing.T) {
		cli("markets", "bybit").want(t, 0, "TRADING STATUS", sizedBTC, "NEW/USDT:USDT", "pre_market")
		cli("markets", "bybit", sizedBTC).want(t, 0, "trading status  trading", "contract size   1",
			"min amount      0.001 contracts", "amount step     0.001 contracts", "min notional    5",
			"fees            taker 0.055%, maker 0.02%")
		got := oneJSON[map[string]any](t, cli("-json", "markets", "bybit", sizedBTC))
		hasKeys(t, "market", got, "exchange_id", "symbol", "settle_asset", "market_type", "trading_status", "native_status",
			"native_id", "asset_class", "listed_at", "taker_fee", "maker_fee", "contract_size", "min_amount", "amount_step",
			"min_cost", "min_notional", "updated_at")
		// An exchange with no market stored is an empty list, however the API
		// writes one.
		cli("markets", "okx").want(t, 0, "none: the API has no markets here")
		if rows := oneJSON[[]any](t, cli("-json", "markets", "okx")); len(rows) != 0 {
			t.Errorf("rows = %v, want none", rows)
		}
	})

	t.Run("tickers, with the API's judgement of each quote", func(t *testing.T) {
		cli("tickers").want(t, 0, "EXCHANGE", "bybit", "okx", "61000.1", "61020.4", "STALE")
		cli("tickers", "bybit").want(t, 0, "24H CHANGE", "+1.5%", "ok")
		// The size the API serves at a price is shown beside it, and nothing
		// where there is none.
		cli("tickers", "bybit", sizedBTC).want(t, 0, "bid         61000.1, size 6.6055\n", "ask         61000.5\n")
		r := cli("tickers", "bybit", sizedBTC)
		r.want(t, 0, "bid         61000.1", "ask         61000.5", "old, ok", "change +1.5%")
		if strings.Contains(r.stdout, "STALE") {
			t.Errorf("a quote made a second ago is called stale:\n%s", r.stdout)
		}
		cli("tickers", "okx", sizedBTC).want(t, 0, "quote       1m old, STALE (no opportunity is built on it)")
		got := oneJSON[map[string]any](t, cli("-json", "tickers", "bybit", sizedBTC))
		hasKeys(t, "ticker", got, "exchange_id", "symbol", "price", "bid", "ask", "high_24h", "low_24h", "volume_24h",
			"change_24h", "source_time", "quote_received_at", "age_ms", "stale", "valid")
		rows := oneJSON[[]map[string]any](t, cli("-json", "tickers"))
		if len(rows) != 1 {
			t.Fatalf("symbols = %d, want 1", len(rows))
		}
		hasKeys(t, "row", rows[0], "symbol", "tickers")
	})

	t.Run("funding rates, with the API's judgement of each reading", func(t *testing.T) {
		cli("funding-rates", "bybit").want(t, 0, "RATE", "0.01%", "8h", "61000.3", "60999.7", "ok")
		cli("funding-rates", "bybit", sizedBTC).want(t, 0, "rate           0.01%, interval 8h", "(in 3h 0m)", "mark price     61000.3")
		cli("funding-rates", "okx", sizedBTC).want(t, 0, "0.03%", "fetched        10m ago, STALE")
		got := oneJSON[map[string]any](t, cli("-json", "funding-rates", "bybit", sizedBTC))
		hasKeys(t, "funding rate", got, "exchange_id", "symbol", "rate", "next_funding_time", "interval_hours", "mark_price",
			"index_price", "next_funding_rate", "previous_funding_rate", "updated_at", "fetched_at", "age_ms", "stale")
	})

	t.Run("a symbol the venue does not list", func(t *testing.T) {
		for _, command := range []string{"markets", "tickers", "funding-rates"} {
			cli(command, "bybit", "NOPE/USDT:USDT").want(t, 1, "not_found", "on bybit", command+" -symbol NOPE bybit")
		}
	})

	t.Run("an exchange the API does not serve", func(t *testing.T) {
		for _, command := range []string{"markets", "tickers", "funding-rates"} {
			cli(command, "kraken").want(t, 1, "exchange kraken not found")
		}
	})

	t.Run("a watch stops when the API refuses the read", func(t *testing.T) {
		cli("tickers", "-watch", "-interval", "10ms", "bybit", "NOPE/USDT:USDT").want(t, 1, "not_found")
	})
}

func TestGemboCLISimulateAgainstTheRealRoutes(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	for _, leg := range []*domain.ArbitrageLeg{&funding.Funding.Long, &funding.Funding.Short} {
		leg.Price, leg.ContractSize = dec("61000"), dec("0.001")
	}
	spread := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second)
	// Both venues' books hold 1 BTC at their best prices and 100 behind.
	mockMarkets := newSizedStore(sizedBTC, "61000", bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
	mockMarkets.arbitrages = []domain.Arbitrage{funding, spread}
	st := &marketDataStore{mockStore: mockMarkets}
	books := map[string]base.DepthReader{
		"bybit": &fakeBook{bids: [][2]string{{"60999", "1"}, {"60900", "100"}}, asks: [][2]string{{"61001", "1"}, {"61100", "100"}}},
		"okx":   &fakeBook{bids: [][2]string{{"60999", "100"}, {"60900", "10000"}}, asks: [][2]string{{"61001", "100"}, {"61100", "10000"}}},
	}
	handler := marketDataHandler(st)
	WithDepthReaders(books)(handler)
	cli := gembo(t, handler)
	fundingArgs := []string{"opportunities", "simulate", "funding", "-symbol", sizedBTC, "-long", "bybit", "-short", "okx"}
	spreadArgs := []string{"opportunities", "simulate", "spread", "-symbol", sizedBTC, "-buy", "bybit", "-sell", "okx", "-size", "1000", "-target-spread", "0.05"}
	with := func(args []string, more ...string) []string { return append(slices.Clone(args), more...) }

	t.Run("funding, with a size in money", func(t *testing.T) {
		// 1000 buys 16 whole contracts of 61 each.
		cli(with(fundingArgs, "-size", "1000", "-size-type", "price", "-hold", "30h")...).want(t, 0,
			"A what-if: nothing was sent or created.", "size         976: 0.016 base, 16 contracts",
			"books        0.016 base walked in each leg's book", "bybit long   in 0.0016% at 61001, out 0.0016% at 60999",
			"spread       at this size in -0.0033%, out -0.0033%",
			// Both books are around 61000, so the whole impact is charged both ways
			// and no gap between them.
			"of it      the books add 0.032 to go in and 0.032 to come out",
			"Held for 30h", "funding: bybit (long)", "okx (short)", "Expected net over the hold:")
	})

	t.Run("funding, with a size in base units and the API's hold", func(t *testing.T) {
		cli(with(fundingArgs, "-size", "0.5")...).want(t, 0, "size         30500: 0.5 base, 500 contracts", "Held for 24h")
	})

	t.Run("a size the levels do not hold has no cost", func(t *testing.T) {
		cli(with(fundingArgs, "-size", "500")...).want(t, 1,
			"the levels run out", "bybit long: going in, the 50 levels read hold less than 500",
			"costs        entry unknown, exit unknown, total unknown",
			"Expected net over the hold: unknown: the costs are not complete",
			"the simulation is incomplete")
		cli(with(spreadArgs, "-size", "100000000")...).want(t, 1,
			"Expected net at the target: unknown: the costs are not complete", "the simulation is incomplete")
	})

	t.Run("funding as json is the API's result", func(t *testing.T) {
		got := oneJSON[map[string]any](t, cli(with([]string{"-json"}, with(fundingArgs, "-size", "0.5", "-slippage", "0.1")...)...))
		hasKeys(t, "simulation", got, "actual_position_size", "quantity", "contracts", "entry_cost", "exit_cost", "total_cost",
			"entry_depth_cost", "exit_depth_cost", "allowance_cost", "depth", "depth_issues",
			"funding_8h", "funding_hold", "hold_hours", "breakeven_hours", "next_pnl", "open_spread_pct", "clean_loop", "hold_simulation",
			"funding_range_24h")
		legs := hasKeys(t, "depth", got["depth"], "quantity", "long", "short", "entry_spread_pct", "exit_spread_pct")
		leg := hasKeys(t, "leg", legs["long"], "exchange_id", "mid", "in", "out", "book_time", "age_ms")
		hasKeys(t, "fill", leg["in"], "avg_price", "worst_price", "impact_pct", "beyond_best_pct", "exhausted", "impact_over_pct")
		// There is no price history, so no range of the spread is served.
		if v, ok := got["spread_range_24h"]; ok {
			t.Errorf("the reply has spread_range_24h = %v", v)
		}
		// With no stored funding history the range says so, and has no values.
		paid := hasKeys(t, "funding_range_24h", got["funding_range_24h"], "min_rate_8h", "max_rate_8h", "mean_rate_8h", "current_rate_8h", "missing")
		if missing, _ := paid["missing"].([]any); paid["min_rate_8h"] != nil || len(missing) != 2 {
			t.Errorf("funding_range_24h = %v, want no values and both legs missing", paid)
		}
		hold := hasKeys(t, "hold_simulation", got["hold_simulation"], "duration_hours", "rows", "net_pnl_pct", "net_pnl_usd")
		rows, _ := hold["rows"].([]any)
		if len(rows) == 0 {
			t.Fatal("the simulation has no rows")
		}
		hasKeys(t, "row", rows[0], "kind", "label", "pnl_usd", "cumulative_usd")
	})

	t.Run("funding, beside what the pair paid", func(t *testing.T) {
		// The range comes from the stored history, and the rest from the
		// history on the opportunity, which the worker puts there.
		past := funding
		body := *funding.Funding
		against, periods := 0, 21
		body.History = &domain.FundingPaid{
			PaidAPR24h: decimal.NewNullDecimal(dec("2.19")), PaidAPR7d: decimal.NewNullDecimal(dec("2.19")),
			Window24h:        domain.FundingWindow{Complete: true, Missing: []domain.FundingMissing{}},
			Window7d:         domain.FundingWindow{Complete: true, Missing: []domain.FundingMissing{}},
			AgainstBuckets7d: &against, Buckets7d: &periods,
			CurrentVsPaid7d: decimal.NewNullDecimal(dec("5")),
		}
		next := time.Now().UTC().Truncate(8 * time.Hour).Add(8 * time.Hour)
		body.Long.NextFundingAt, body.Short.NextFundingAt = next, next
		past.Funding = &body
		paidMarkets := newSizedStore(sizedBTC, "61000", bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
		paidMarkets.arbitrages = []domain.Arbitrage{past}
		h := marketDataHandler(&marketDataStore{mockStore: paidMarkets})
		WithDepthReaders(books)(h)
		WithFundingHistory(storedPairs{stored: map[string]domain.ContractFundingHistory{
			"bybit": paidEvery8h("0.0001"), "okx": paidEvery8h("0.00012"),
		}})(h)

		gembo(t, h)(with(fundingArgs, "-size", "0.5")...).want(t, 0,
			"paid         24h 2.19%, 7d 2.19% (APR; current APR 10.95%); against 7d 0/21",
			"paid per 8h  0.002% to 0.002%, mean 0.002%, over the last 24h; net rate now 0.01%",
			"Warning: the projection assumes a rate the pair has not paid recently: over the last 7 days the current APR is 5 times the 2.19% APR it paid.")
	})

	t.Run("spread", func(t *testing.T) {
		cli(spreadArgs...).want(t, 0, "A what-if: nothing was sent or created.", "size         1000 on each side",
			"target 0.05%", "Expected net at the target:")
		got := oneJSON[map[string]any](t, cli(with([]string{"-json"}, spreadArgs...)...))
		hasKeys(t, "simulation", got, "position_size", "entry_spread_pct", "target_spread_pct", "spread_capture_pct",
			"entry_cost", "exit_cost", "total_cost", "entry_depth_cost", "exit_depth_cost", "allowance_cost", "depth", "depth_issues",
			"gross_pnl", "net_pnl", "net_pnl_pct", "breakeven_spread_pct")
	})

	t.Run("the other way round is refused, saying which way round there is one", func(t *testing.T) {
		cli("opportunities", "simulate", "funding", "-symbol", sizedBTC, "-long", "okx", "-short", "bybit", "-size", "1").
			want(t, 1, "there is one the other way round: long bybit, short okx")
	})

	t.Run("no opportunity for the pair", func(t *testing.T) {
		cli("opportunities", "simulate", "funding", "-symbol", "ETH/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "1").
			want(t, 1, "there is no funding opportunity for ETH/USDT:USDT, long bybit, short okx")
	})
}

func TestGemboCLIOpenChecksTheEdgeAgainstTheRealRoutes(t *testing.T) {
	// open is the built CLI against a handler that has the opportunities given.
	open := func(t *testing.T, arbs ...domain.Arbitrage) (func(...string) cliRun, *mockPositionStore) {
		h, ps := newGuardHandler(&fakeGuardStore{})
		st := h.store.(*mockStore)
		// The spread to close at is 0.50% with these books.
		spreadBooks(st, 0)
		st.arbitrages = arbs
		h.store = &marketDataStore{mockStore: st} // the API reads by key, as Redis does
		cli := gembo(t, h)
		return func(more ...string) cliRun { return cli(append(slices.Clone(openHalfBTC), more...)...) }, ps
	}
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	spread := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second)

	for name, tc := range map[string]struct {
		arbs    []domain.Arbitrage
		args    []string
		code    int
		want    []string
		created int
	}{
		"funding below the minimum": {
			[]domain.Arbitrage{funding}, []string{"-min-net-apr", "50"}, 1,
			[]string{"the net APR after fees is 10.74%, below -min-net-apr 50: nothing was created"}, 0,
		},
		"funding at least the minimum": {
			[]domain.Arbitrage{funding}, []string{"-min-net-apr", "10"}, 0,
			[]string{"edge      net APR after fees 10.74%", "Created position"}, 1,
		},
		"spread below the minimum": {
			[]domain.Arbitrage{spread}, []string{"-target-spread", "0.1", "-min-net-spread", "0.2"}, 1,
			[]string{"the net spread is 0.1%, below -min-net-spread 0.2: nothing was created"}, 0,
		},
		"spread at least the minimum": {
			[]domain.Arbitrage{spread}, []string{"-target-spread", "0.1", "-min-net-spread", "0.05"}, 0,
			[]string{"edge      net spread 0.1% (spread 0.31% less round-trip fees 0.21%)", "Created position"}, 1,
		},
		"gone": {
			nil, []string{"-min-net-apr", "0"}, 1,
			[]string{"there is no funding opportunity for " + sizedBTC}, 0,
		},
		"no minimum and no opportunity": {
			nil, nil, 0,
			[]string{"so nothing is compared", "Created position"}, 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli, ps := open(t, tc.arbs...)
			cli(tc.args...).want(t, tc.code, tc.want...)
			if n := storedPositions(ps); n != tc.created {
				t.Fatalf("stored positions = %d, want %d", n, tc.created)
			}
		})
	}

	t.Run("json carries the opportunity that was read", func(t *testing.T) {
		h, _ := newGuardHandler(&fakeGuardStore{})
		h.store.(*mockStore).arbitrages = []domain.Arbitrage{funding}
		got := oneJSON[map[string]any](t, gembo(t, h)(append([]string{"-json"}, openHalfBTC...)...))
		hasKeys(t, "output", got, "preflight", "opportunity", "position")
		hasKeys(t, "opportunity", got["opportunity"], "type", "symbol", "funding", "updated_at")
	})
}
