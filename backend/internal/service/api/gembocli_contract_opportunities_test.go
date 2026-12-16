package api

// The gembo commands that find an opportunity and follow its funding (issues
// #132 and #133), run as the built CLI against the real handlers. See
// gembocli_contract_test.go for why.

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// identified is an opportunity as the worker writes it, with its key and version.
func identified(a domain.Arbitrage) domain.Arbitrage {
	if err := a.Identify(); err != nil {
		panic(err)
	}
	return a
}

// contractFundingOpp is a funding opportunity with the quotes made quoteAge ago.
func contractFundingOpp(symbol, longEx, shortEx, apr, netAPR, openSpread string, quoteAge time.Duration) domain.Arbitrage {
	now := time.Now().UTC()
	quote := domain.QuoteTimes{SourceTime: now.Add(-quoteAge), ReceivedAt: now.Add(-quoteAge)}
	leg := func(ex, rate string, bid, ask string) domain.ArbitrageLeg {
		return domain.ArbitrageLeg{
			ExchangeID: ex, FundingRate: dec(rate), IntervalHours: 8, Rate8h: dec(rate), NextFundingAt: now.Add(3 * time.Hour),
			Bid: dec(bid), Ask: dec(ask), MarkPrice: dec(ask), TakerFeePct: dec("0.055"), Quote: quote, FundingFetchedAt: now.Add(-20 * time.Second),
		}
	}
	return identified(domain.Arbitrage{
		Type: domain.ArbitrageTypeFunding, Symbol: symbol, ExchangeA: longEx, ExchangeB: shortEx, UpdatedAt: now,
		Funding: &domain.FundingArbitrage{
			Long: leg(longEx, "0.00005", "61000.1", "61000.5"), Short: leg(shortEx, "0.00015", "61020", "61020.4"),
			NetRate8h: dec("0.0001"), APR: dec(apr), OpenSpread: dec(openSpread),
			Fees:        domain.ArbitrageFees{OpenFeesPct: dec("0.105"), CloseFeesPct: dec("0.105"), RoundTripFeesPct: dec("0.21"), NetAPRAfterFees: dec(netAPR)},
			NextPayment: domain.NextPaymentInfo{ExchangeID: "both", Side: domain.PositionSideLong, Rate: dec("0.0001"), PaymentPct: dec("0.0001"), At: now.Add(3 * time.Hour), TimeUntilSecs: 10800},
		},
	})
}

func contractSpreadOpp(symbol, buyEx, sellEx, spread, net string, quoteAge time.Duration) domain.Arbitrage {
	now := time.Now().UTC()
	quote := domain.QuoteTimes{SourceTime: now.Add(-quoteAge), ReceivedAt: now.Add(-quoteAge)}
	return identified(domain.Arbitrage{
		Type: domain.ArbitrageTypeSpread, Symbol: symbol, ExchangeA: buyEx, ExchangeB: sellEx, UpdatedAt: now,
		Spread: &domain.SpreadArbitrage{
			BuyExchangeID: buyEx, SellExchangeID: sellEx, BuyAsk: dec("61000.5"), SellBid: dec("61190"), BuyQuote: quote, SellQuote: quote,
			SpreadPct: dec(spread), NetSpreadPct: dec(net),
			Fees: domain.SpreadArbitrageFees{BuyTakerFeePct: dec("0.055"), SellTakerFeePct: dec("0.05"), OpenFeesPct: dec("0.105"), CloseFeesPct: dec("0.105"), RoundTripFeesPct: dec("0.21")},
		},
	})
}

func TestGemboCLIOpportunitiesAgainstTheRealRoutes(t *testing.T) {
	// BTC's history covers the week, ETH's only the last day.
	paid := contractFundingOpp("BTC/USDT:USDT", "bybit", "okx", "10.95", "10.74", "0.0311", 2*time.Second)
	against, periods := 3, 21
	paid.Funding.History = &domain.FundingPaid{
		PaidAPR24h: decimal.NewNullDecimal(dec("12.5")), PaidAPR7d: decimal.NewNullDecimal(dec("2.19")),
		Window24h:        domain.FundingWindow{Complete: true, Missing: []domain.FundingMissing{}},
		Window7d:         domain.FundingWindow{Complete: true, Missing: []domain.FundingMissing{}},
		AgainstBuckets7d: &against, Buckets7d: &periods,
		CurrentVsPaid7d: decimal.NewNullDecimal(dec("5")),
	}
	young := contractFundingOpp("ETH/USDT:USDT", "gate", "binance", "30", "29.79", "-0.01", 30*time.Second)
	young.Funding.History = &domain.FundingPaid{
		PaidAPR24h: decimal.NewNullDecimal(dec("40")),
		Window24h:  domain.FundingWindow{Complete: true, Missing: []domain.FundingMissing{}},
		Window7d: domain.FundingWindow{Missing: []domain.FundingMissing{
			{ExchangeID: "binance", Side: domain.PositionSideShort, Reason: domain.FundingListedAfterWindowStart},
		}},
	}
	// BTC's sizes at the touch are known both ways, ETH's are not.
	paid.Funding.EntryTopUSD = decimal.NewNullDecimal(dec("38512.5"))
	paid.Funding.ExitTopUSD = decimal.NewNullDecimal(dec("236000"))
	deep := contractSpreadOpp("BTC/USDT:USDT", "bybit", "okx", "0.31", "0.1", 2*time.Second)
	deep.Spread.EntryTopUSD = decimal.NewNullDecimal(dec("950.7"))
	st := &mockStore{arbitrages: []domain.Arbitrage{
		paid,
		young,
		deep,
		contractSpreadOpp("ETH/USDT:USDT", "gate", "binance", "0.1", "-0.11", 30*time.Second),
	}}
	h := newTestHandler(newMockPositionStore(), st)
	srv := gemboServer(t, h)
	cli := func(args ...string) cliRun { return runGembo(t, srv.URL, "", args...) }

	t.Run("funding, best APR first, with what the API recommends", func(t *testing.T) {
		r := cli("opportunities", "funding")
		r.want(t, 0, "Funding opportunities on "+srv.URL,
			"1. ETH/USDT:USDT", "long gate, short binance",
			"2. BTC/USDT:USDT", "long bybit, short okx", "RECOMMENDED",
			"APR 30%", "net APR after fees 29.79% (round trip 0.21%)", "net rate 0.01% per 8h",
			"61000.1", "61020.4", "0.005%", "0.015%", "8h", "0.055%",
			"next payment", "on both legs together: +0.01% of the size",
			"open: gembo -api "+srv.URL+" positions open -symbol BTC/USDT:USDT -long bybit -short okx -size SIZE")
		// Only BTC is recommended: ETH's open spread is negative.
		if n := strings.Count(r.stdout, "RECOMMENDED"); n != 1 {
			t.Errorf("RECOMMENDED shown %d times, want once:\n%s", n, r.stdout)
		}
		if strings.Contains(r.stdout, "buy (long)") {
			t.Errorf("a spread row is in the funding list:\n%s", r.stdout)
		}
	})

	t.Run("funding filters", func(t *testing.T) {
		r := cli("opportunities", "funding", "-recommended")
		r.want(t, 0, "BTC/USDT:USDT")
		if strings.Contains(r.stdout, "ETH/USDT") {
			t.Errorf("a row that is not recommended is shown:\n%s", r.stdout)
		}
		// ETH's quotes are 30 s old, BTC's 2 s.
		r = cli("opportunities", "funding", "-max-age", "10s")
		r.want(t, 0, "BTC/USDT:USDT")
		if strings.Contains(r.stdout, "ETH/USDT") {
			t.Errorf("a row with old quotes is shown:\n%s", r.stdout)
		}
		cli("opportunities", "funding", "-max-age", "5m", "-min-net-apr", "20").want(t, 0, "ETH/USDT:USDT")
		cli("opportunities", "funding", "-exchange", "okx", "-symbol", "BTC").want(t, 0, "BTC/USDT:USDT")
		cli("opportunities", "funding", "-short").want(t, 0, "SYMBOL", "NET APR", "yes", "no")
	})

	t.Run("what each pair paid, from the history the route serves", func(t *testing.T) {
		r := cli("opportunities", "funding")
		r.want(t, 0, "paid 24h 12.5%, paid 7d 2.19% (APR); against 7d 3/21", "paid 24h 40%, paid 7d — (APR); against 7d —")

		// ETH's week is not covered, so it fails both filters, and comes last.
		for _, filter := range [][]string{{"-min-paid-apr-7d", "-100"}, {"-max-against-7d", "21"}, {"-complete-only"}} {
			r = cli(append([]string{"opportunities", "funding", "-short"}, filter...)...)
			r.want(t, 0, "BTC/USDT:USDT")
			if strings.Contains(r.stdout, "ETH/USDT") {
				t.Errorf("%v shows a pair whose week is not covered:\n%s", filter, r.stdout)
			}
		}
		r = cli("opportunities", "funding", "-short", "-sort", "paid7d")
		r.want(t, 0, "most paid over 7 days first", "PAID 7D")
		if strings.Index(r.stdout, "BTC/USDT") > strings.Index(r.stdout, "ETH/USDT") {
			t.Errorf("the pair whose week is not covered is not last:\n%s", r.stdout)
		}
	})

	t.Run("the top of book each pair holds, and the filter on it", func(t *testing.T) {
		r := cli("opportunities", "funding")
		r.want(t, 0, "top $ 38.5k to go in, 236k to come out", "top $ — to go in, — to come out")
		cli("opportunities", "funding", "-short").want(t, 0, "TOP $", "38.5k", "—")
		cli("opportunities", "spread", "-short").want(t, 0, "TOP $", "950", "—")

		for _, kind := range []string{"funding", "spread"} {
			r = cli("opportunities", kind, "-short", "-min-top-usd", "900")
			r.want(t, 0, "BTC/USDT:USDT")
			if strings.Contains(r.stdout, "ETH/USDT") {
				t.Errorf("%s: a pair whose value is not known passes -min-top-usd:\n%s", kind, r.stdout)
			}
		}
		cli("opportunities", "spread", "-min-top-usd", "951").want(t, 0, "none match the filters (2 in all)")

		rows := oneJSON[[]map[string]any](t, cli("-json", "opportunities", "funding", "-min-top-usd", "1000"))
		if len(rows) != 1 {
			t.Fatalf("rows = %d, want BTC's only", len(rows))
		}
		f := hasKeys(t, "funding", rows[0]["funding"], "entry_top_usd", "exit_top_usd")
		if f["entry_top_usd"] != "38512.5" {
			t.Errorf("entry_top_usd = %v, want the API's string", f["entry_top_usd"])
		}
	})

	t.Run("funding as json keeps the API's rows", func(t *testing.T) {
		rows := oneJSON[[]map[string]any](t, cli("-json", "opportunities", "funding"))
		if len(rows) != 2 {
			t.Fatalf("rows = %d, want the 2 funding ones", len(rows))
		}
		for _, row := range rows {
			hasKeys(t, "row", row, "type", "symbol", "funding", "updated_at")
			f := hasKeys(t, "funding", row["funding"], "long", "short", "net_rate_8h", "apr", "open_spread", "fees", "next_payment", "recommended")
			for _, side := range []string{"long", "short"} {
				hasKeys(t, side, f[side], "exchange_id", "funding_rate", "interval_hours", "next_funding_at", "bid", "ask", "mark_price", "taker_fee_pct", "quote", "funding_fetched_at")
				hasKeys(t, side+".quote", f[side].(map[string]any)["quote"], "source_time", "received_at")
			}
			hasKeys(t, "fees", f["fees"], "round_trip_fees_pct", "net_apr_after_fees")
			hasKeys(t, "next_payment", f["next_payment"], "exchange_id", "side", "payment_pct", "at", "time_until_secs")
			history := hasKeys(t, "history", f["history"], "paid_apr_24h", "paid_apr_7d", "window_24h", "window_7d",
				"against_buckets_7d", "buckets_7d", "current_vs_paid_7d")
			window := hasKeys(t, "window_7d", history["window_7d"], "complete", "missing")
			if row["symbol"] == "ETH/USDT:USDT" {
				missing, _ := window["missing"].([]any)
				if len(missing) != 1 {
					t.Fatalf("missing = %v, want one leg", window["missing"])
				}
				hasKeys(t, "missing", missing[0], "exchange_id", "side", "reason")
			}
		}
	})

	t.Run("spread, best net spread first", func(t *testing.T) {
		r := cli("opportunities", "spread")
		r.want(t, 0, "Spread opportunities on "+srv.URL,
			"1. BTC/USDT:USDT", "buy (long) bybit, sell (short) okx",
			"spread 0.31%, round-trip fees 0.21%, net spread 0.1%",
			"2. ETH/USDT:USDT", "net spread -0.11%",
			"ask 61000.5", "bid 61190",
			"positions open -symbol BTC/USDT:USDT -long bybit -short okx -size SIZE -target-spread TARGET -stop-loss-spread STOP")
		if strings.Contains(r.stdout, "RECOMMENDED") || strings.Contains(r.stdout, "APR") {
			t.Errorf("a funding row is in the spread list:\n%s", r.stdout)
		}
		cli("opportunities", "spread", "-min-net-spread", "0").want(t, 0, "BTC/USDT:USDT")
		cli("opportunities", "spread", "-max-age", "10s").want(t, 0, "BTC/USDT:USDT")
	})

	t.Run("spread as json keeps the API's rows", func(t *testing.T) {
		rows := oneJSON[[]map[string]any](t, cli("-json", "opportunities", "spread"))
		if len(rows) != 2 {
			t.Fatalf("rows = %d, want the 2 spread ones", len(rows))
		}
		for _, row := range rows {
			hasKeys(t, "row", row, "type", "symbol", "spread", "updated_at")
			s := hasKeys(t, "spread", row["spread"], "buy_exchange_id", "sell_exchange_id", "buy_ask", "sell_bid", "buy_quote", "sell_quote", "spread_pct", "fees", "net_spread_pct")
			hasKeys(t, "buy_quote", s["buy_quote"], "source_time", "received_at")
			hasKeys(t, "fees", s["fees"], "round_trip_fees_pct")
		}
	})
}

func TestGemboCLIPositionsFundingAgainstTheRealRoutes(t *testing.T) {
	ps := newMockPositionStore()
	h := newTestHandler(ps, &mockStore{})
	p := openPositionFor(ps)
	at := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	ps.funding[p.ID] = []domain.FundingPayment{
		{ID: "f1", UserID: "test-user-id", PositionID: p.ID, ExchangeID: "okx", Leg: "short", Symbol: sizedBTC, Rate: dec("0.0003"), Payment: dec("0.1834"), FundedAt: at},
		{ID: "f2", UserID: "test-user-id", PositionID: p.ID, ExchangeID: "bybit", Leg: "long", Symbol: sizedBTC, Rate: dec("0.0001"), Payment: dec("-0.0612"), FundedAt: at},
		{ID: "f3", UserID: "someone-else", PositionID: p.ID, ExchangeID: "okx", Leg: "short", Symbol: sizedBTC, Rate: dec("0.5"), Payment: dec("999"), FundedAt: at},
	}
	srv := gemboServer(t, h)
	cli := func(args ...string) cliRun { return runGembo(t, srv.URL, "", args...) }

	t.Run("lists each payment with the sums", func(t *testing.T) {
		r := cli("positions", "funding", p.ID)
		r.want(t, 0, "Funding payments of position "+p.ID, sizedBTC,
			"2026-12-09T08:00:00Z", "okx", "0.03%", "+0.1834", "bybit", "0.01%", "-0.0612",
			"long leg  -0.0612 (1 payment(s))", "short leg  +0.1834 (1 payment(s))", "total     +0.1222")
		if strings.Contains(r.stdout, "999") {
			t.Errorf("another user's payment is shown:\n%s", r.stdout)
		}
	})

	t.Run("json is the API's list", func(t *testing.T) {
		rows := oneJSON[[]map[string]any](t, cli("-json", "positions", "funding", p.ID))
		if len(rows) != 2 {
			t.Fatalf("rows = %d, want the 2 of this user", len(rows))
		}
		for _, row := range rows {
			hasKeys(t, "payment", row, "exchange_id", "leg", "symbol", "rate", "payment", "funded_at")
		}
	})

	t.Run("a position with no payments says so", func(t *testing.T) {
		second := *p
		second.ID = "p-quiet"
		ps.positions[second.ID] = &second
		cli("positions", "funding", "p-quiet").want(t, 0, "none recorded yet")
	})

	t.Run("a position that is not there is an error, not an empty list", func(t *testing.T) {
		cli("positions", "funding", "missing").want(t, 1, "not_found")
	})
}
