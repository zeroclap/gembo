package api

// When to enter a funding pair and when to leave it, as the routes serve it
// (issue #366). internal/pkg/fundingtiming has the tests of the calculation.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// largeChargeSoon is the pair of the issue, 10 minutes before the payment that
// both legs have together: the long leg pays 0.10 % every 8 hours and the short
// one receives 0.02 % every hour.
func largeChargeSoon() (opp domain.Arbitrage, rates []domain.FundingRate, at time.Time) {
	now := time.Now().UTC()
	at = now.Add(10 * time.Minute).Truncate(time.Second)
	opp = contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	f := opp.Funding
	f.Long.FundingRate, f.Long.IntervalHours, f.Long.NextFundingAt = dec("0.001"), 8, at
	f.Short.FundingRate, f.Short.IntervalHours, f.Short.NextFundingAt = dec("0.0002"), 1, at
	for _, leg := range []*domain.ArbitrageLeg{&f.Long, &f.Short} {
		leg.Price, leg.ContractSize = dec("61000"), dec("0.001")
		rates = append(rates, domain.FundingRate{
			ExchangeID: leg.ExchangeID, Symbol: sizedBTC, Rate: leg.FundingRate, IntervalHours: leg.IntervalHours,
			NextFundingTime: at, UpdatedAt: now, FetchedAt: now,
		})
	}
	return identified(opp), rates, at
}

func checkWait(t *testing.T, timing *domain.FundingTiming, at time.Time) {
	t.Helper()
	if timing == nil || timing.Entry == nil {
		t.Fatalf("timing = %+v", timing)
	}
	e := timing.Entry
	if e.Advice != domain.FundingEnterWait || !e.AfterPaymentAt.Equal(at) || !e.SavesPct.Decimal.Equal(dec("0.08")) {
		t.Errorf("entry = %+v, want to wait until after %s and save 0.08", e, at)
	}
	if !timing.LongNext.PaymentPct.Equal(dec("-0.1")) || !timing.ShortNext.PaymentPct.Equal(dec("0.02")) {
		t.Errorf("legs pay %+v and %+v", timing.LongNext, timing.ShortNext)
	}
}

func TestFundingOpportunitiesSayWhenToEnter(t *testing.T) {
	opp, _, at := largeChargeSoon()
	unknown := contractFundingOpp("ETH/USDT:USDT", "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	unknown.Funding.Short.IntervalHours = 0
	st := &marketDataStore{mockStore: &mockStore{arbitrages: []domain.Arbitrage{opp, unknown}}}
	h := marketDataHandler(st)

	for _, query := range []string{"", "?symbol=" + sizedBTC, "?limit=10"} {
		for _, row := range data[[]domain.Arbitrage](t, callGuard(h, "GET", "/v1/arbitrage/funding"+query, "")) {
			if row.Symbol == sizedBTC {
				checkWait(t, row.Funding.Timing, at)
				// The version is of the terms, which the time of day does not change.
				if version, err := row.ContentVersion(); err != nil || version != opp.Version {
					t.Errorf("version %q (%v), want the stored %q", version, err, opp.Version)
				}
				continue
			}
			if tm := row.Funding.Timing; tm == nil || tm.Unknown != domain.FundingTimingNoInterval || tm.Entry != nil {
				t.Errorf("with an unknown interval: %+v", tm)
			}
		}
	}
}

func TestSimulateComparesALaterEntry(t *testing.T) {
	opp, _, at := largeChargeSoon()
	h := marketDataHandler(&marketDataStore{mockStore: &mockStore{arbitrages: []domain.Arbitrage{opp}}})
	WithFundingHistory(storedPairs{stored: map[string]domain.ContractFundingHistory{
		"bybit": paidEvery8h("0.0001"), "okx": paidEvery8h("0.0003"),
	}})(h)
	post := func(more string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newAuthRequest("POST", "/v1/arbitrage/funding/simulate", strings.NewReader(
			`{"symbol":"`+sizedBTC+`","long_exchange_id":"bybit","short_exchange_id":"okx","size_type":"quantity","quantity":"0.5","slippage_pct":"0"`+more+`}`)))
		return rec
	}
	enter := at.Add(time.Minute)
	got := data[domain.SimulationResult](t, post(`,"enter_at":"`+enter.Format(time.RFC3339)+`"`))
	if got.EnterAt == nil || !got.EnterAt.Equal(enter) || got.EnterNow == nil {
		t.Errorf("a later entry: at %v, now %+v", got.EnterAt, got.EnterNow)
	}
	// What the pair really paid is beside the prediction.
	if n := len(got.RecentPayments.Payments); n < 2 || !got.RecentPayments.Payments[0].NetPct.Equal(dec("0.02")) {
		t.Errorf("recent payments = %+v", got.RecentPayments)
	}
	if got := data[domain.SimulationResult](t, post("")); got.EnterAt != nil || got.EnterNow != nil {
		t.Errorf("an entry now has a later one: %+v", got.EnterAt)
	}

	for name, value := range map[string]string{
		"not a time":           "soon",
		"in the past":          time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		"after the hold's end": time.Now().Add(25 * time.Hour).UTC().Format(time.RFC3339),
	} {
		if rec := post(`,"enter_at":"` + value + `"`); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d: %s", name, rec.Code, rec.Body.String())
		}
	}
}

// timedPosition is an open position of the pair, with what its figures are read
// from.
func timedPosition(t *testing.T) (*Handler, *marketDataStore, *domain.Position, time.Time) {
	t.Helper()
	h, _, _, p := marginHandler(t)
	_, rates, at := largeChargeSoon()
	mock := h.store.(*mockStore)
	now := time.Now().UTC()
	for _, venue := range []string{"bybit", "okx"} {
		mock.tickers[marketKey(venue, sizedBTC)] = domain.Ticker{
			ExchangeID: venue, Symbol: sizedBTC, Price: dec("61000"), Bid: dec("60999"), Ask: dec("61001"),
			SourceTime: now, ReceivedAt: now, QuoteReceivedAt: now,
		}
		m := mock.markets[marketKey(venue, sizedBTC)]
		m.TakerFee = dec("0.0005")
		mock.markets[marketKey(venue, sizedBTC)] = m
	}
	st := &marketDataStore{mockStore: mock, fundingRates: rates}
	h.store = st
	WithFundingHistory(storedPairs{stored: map[string]domain.ContractFundingHistory{
		"bybit": paidEvery8h("0.0001"), "okx": paidEvery8h("0.0003"),
	}})(h)
	p.LongNotional, p.ShortNotional = dec("1000"), dec("1000")
	return h, st, p, at
}

func TestAnOpenFundingPositionSaysWhatLeavingComesTo(t *testing.T) {
	h, st, p, at := timedPosition(t)
	show := func() positionView { return data[positionView](t, callGuard(h, "GET", "/v1/positions/p1", "")) }
	list := func() positionView {
		return data[[]positionView](t, callGuard(h, "GET", "/v1/positions", ""))[0]
	}

	for name, get := range map[string]func() positionView{"show": show, "list": list} {
		got := get()
		if got.FundingTiming == nil || got.FundingTiming.Exit == nil {
			t.Fatalf("%s: timing = %+v", name, got.FundingTiming)
		}
		x := got.FundingTiming.Exit
		if !x.Charge.At.Equal(at) || !x.Charge.PaymentPct.Equal(dec("-0.08")) || !x.Charge.PaymentUSD.Decimal.Equal(dec("-0.8")) ||
			!x.MadeUpAt.Equal(at.Add(4*time.Hour)) || !x.HoldPct.Equal(dec("0.06")) {
			t.Errorf("%s: exit = %+v", name, x)
		}
		// Four taker fees of 0.05 %, and both books' widths of 2 at 61,000.
		if !x.RoundTripFeesPct.Decimal.Equal(dec("0.2")) || !x.BookCostPct.Decimal.Round(4).Equal(dec("0.0066")) ||
			!x.ReopenPct.Decimal.Round(4).Equal(dec("-0.0666")) {
			t.Errorf("%s: fees %v, books %v, reopen %v", name, x.RoundTripFeesPct, x.BookCostPct, x.ReopenPct)
		}
		if (got.RecentPayments != nil) != (name == "show") {
			t.Errorf("%s: recent payments = %+v", name, got.RecentPayments)
		}
	}

	// Held the other way round, the pair pays the rest of the time.
	p.LongExchangeID, p.ShortExchangeID = "okx", "bybit"
	x := show().FundingTiming.Exit
	if x == nil || !x.Charge.At.Equal(at.Add(time.Hour)) || !x.Charge.PaymentPct.Equal(dec("-0.02")) {
		t.Errorf("held the other way: %+v", x)
	}
	p.LongExchangeID, p.ShortExchangeID = "bybit", "okx"

	// Without a quote the reopening has no price, and the rest stands.
	delete(st.tickers, marketKey("okx", sizedBTC))
	if x := show().FundingTiming.Exit; x == nil || x.ReopenPct.Valid || x.BookCostPct.Valid || !x.RoundTripFeesPct.Valid {
		t.Errorf("without a quote: %+v", x)
	}

	// Without a fresh rate there is no advice.
	st.fundingRates[1].FetchedAt = time.Now().Add(-24 * time.Hour)
	st.fundingRates[1].UpdatedAt = st.fundingRates[1].FetchedAt
	if got := show().FundingTiming; got.Unknown != domain.FundingTimingNoRate || got.Exit != nil || got.LongNext == nil {
		t.Errorf("without a fresh rate: %+v", got)
	}
}

func TestOnlyAFundingPositionThatHoldsBothLegsHasATiming(t *testing.T) {
	for name, change := range map[string]func(*domain.Position){
		"closed":       func(p *domain.Position) { p.Status = domain.PositionStatusClosed },
		"closing":      func(p *domain.Position) { p.Status = domain.PositionStatusClosing },
		"a spread one": func(p *domain.Position) { p.ArbitrageType = domain.ArbitrageTypeSpread },
		"with one leg": func(p *domain.Position) { p.ShortFilledBaseQty = decimal.Zero },
		"not yet filled": func(p *domain.Position) {
			p.LongFilledBaseQty, p.ShortFilledBaseQty = decimal.Zero, decimal.Zero
		},
	} {
		h, _, p, _ := timedPosition(t)
		change(p)
		got := data[positionView](t, callGuard(h, "GET", "/v1/positions/p1", ""))
		if got.FundingTiming != nil || got.RecentPayments != nil {
			t.Errorf("%s: timing %+v, recent %+v", name, got.FundingTiming, got.RecentPayments)
		}
	}
}

func TestPreflightWarnsOfAChargeAndStillOpens(t *testing.T) {
	h, st, _, at := timedPosition(t)
	body := `{"symbol":"` + sizedBTC + `","long_exchange_id":"bybit","short_exchange_id":"okx","size_type":"quantity","requested_size":"0.5"}`
	preflight := func() (warned []string, res openPreflightResponse) {
		res = data[openPreflightResponse](t, callGuard(h, "POST", "/v1/positions/preflight-open", body))
		for _, w := range res.Warnings {
			if w.Code == codeFundingChargeDue {
				warned = append(warned, w.Message)
			}
		}
		for _, e := range res.Errors {
			if e.Code == codeFundingChargeDue {
				t.Error("the charge is an error")
			}
		}
		return warned, res
	}

	warned, with := preflight()
	if len(warned) != 1 || !strings.Contains(warned[0], "0.08% of the size is due at "+at.Format("15:04")) ||
		!strings.Contains(warned[0], "opening after "+at.Add(time.Minute).Format("15:04")+" UTC saves 0.08%") {
		t.Errorf("warned %q", warned)
	}

	// The same without the charge: nothing else changes.
	for i := range st.fundingRates {
		st.fundingRates[i].NextFundingTime = at.Add(4 * time.Hour)
	}
	warned, without := preflight()
	if len(warned) != 0 {
		t.Errorf("warned of a charge that is hours off: %q", warned)
	}
	if with.CanOpen != without.CanOpen || len(with.Errors) != len(without.Errors) {
		t.Errorf("can_open %v with the charge due and %v without", with.CanOpen, without.CanOpen)
	}

	st.fundingRates = nil
	if warned, _ := preflight(); len(warned) != 0 {
		t.Errorf("warned with no rate known: %q", warned)
	}
}

func TestGemboCLIFundingTimingAgainstTheRealRoutes(t *testing.T) {
	h, st, _, at := timedPosition(t)
	opp, _, _ := largeChargeSoon()
	opp.Funding.Long.NextFundingAt, opp.Funding.Short.NextFundingAt = at, at
	st.arbitrages = []domain.Arbitrage{opp}
	cli := gembo(t, h)
	wait := at.Add(time.Minute).Format(time.RFC3339)

	cli("opportunities", "funding").want(t, 0, "enter wait until "+wait, "saves 0.08%", "long -0.1% at", "short +0.02% at")
	cli("opportunities", "funding", "-short").want(t, 0, "ENTER", wait+" saves 0.08%")
	cli("positions", "show", "p1").want(t, 0, "next funding  long -0.1% (-1 USD) at", "net charge  -0.08% (-0.8 USD)",
		"made up for by "+at.Add(4*time.Hour).Format(time.RFC3339), "hold: +0.06%", "paid lately", "+0.02%")
	cli("opportunities", "simulate", "funding", "-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "0.5", "-enter-at", "soon").
		want(t, 2, "-enter-at")
}
