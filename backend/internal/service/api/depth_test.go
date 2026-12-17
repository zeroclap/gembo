package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// fakeBook is one venue's order book, served for any market, as read age ago.
type fakeBook struct {
	bids, asks [][2]string // price, then size in contracts; best first
	age        time.Duration
	err        error

	mu    sync.Mutex
	asked []int // the levels asked for by each read
}

func (f *fakeBook) FetchOrderBook(_ context.Context, symbol string, limit int) (base.OrderBook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, limit)
	if f.err != nil {
		return base.OrderBook{}, f.err
	}
	side := func(rows [][2]string) []base.BookLevel {
		out := make([]base.BookLevel, len(rows))
		for i, r := range rows {
			out[i] = base.BookLevel{Price: dec(r[0]), Amount: dec(r[1])}
		}
		return out
	}
	now := time.Now()
	return base.OrderBook{
		Symbol: symbol, Bids: side(f.bids), Asks: side(f.asks),
		SourceTime: now.Add(-f.age), ReceivedAt: now,
	}, nil
}

func (f *fakeBook) reads() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

// evenBook quotes one price each side, deep enough for any test size. The bids
// and asks are half a percent from the middle of 100.
func evenBook(contracts string) *fakeBook {
	return &fakeBook{bids: [][2]string{{"99.5", contracts}}, asks: [][2]string{{"100.5", contracts}}}
}

// walkedBooks are two books around 100 in which a size of 2 BTC walks two
// levels on every side: bybit's contract is 1 BTC, and okx's 0.01 BTC, so its
// amounts are 100 times as many.
//
//	bybit: buys 100.15 on average, sells 99.85  (impact 0.15 %, 0.05 beyond the best)
//	okx:   buys 100.3,             sells 99.7   (impact 0.3 %, 0.1 beyond the best)
//
// Both are around 100: bybit's best prices are 99.9 and 100.1, okx's 99.8 and
// 100.2.
func walkedBooks() (bybit, okx *fakeBook) {
	bybit = &fakeBook{
		bids: [][2]string{{"99.9", "1"}, {"99.8", "100"}},
		asks: [][2]string{{"100.1", "1"}, {"100.2", "100"}},
	}
	okx = &fakeBook{
		bids: [][2]string{{"99.8", "100"}, {"99.6", "10000"}},
		asks: [][2]string{{"100.2", "100"}, {"100.4", "10000"}},
	}
	return bybit, okx
}

// depthHandler has one funding and one spread opportunity for BTC, long (buy) on
// bybit and short (sell) on okx, with no fees and no open spread, so that every
// cost is what the books or the allowance add. The pair trades at 100.
func depthHandler(bybit, okx base.DepthReader) *Handler {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0", time.Second)
	for _, leg := range []*domain.ArbitrageLeg{&funding.Funding.Long, &funding.Funding.Short} {
		leg.Price, leg.ContractSize, leg.TakerFeePct = dec("100"), dec("1"), decimal.Zero
	}
	funding.Funding.Fees = domain.ArbitrageFees{}
	spread := contractSpreadOpp(sizedBTC, "bybit", "okx", "1", "1", time.Second)
	spread.Spread.BuyAsk, spread.Spread.SellBid, spread.Spread.Fees = dec("99"), dec("101"), domain.SpreadArbitrageFees{}

	st := newSizedStore(sizedBTC, "100", bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
	st.arbitrages = []domain.Arbitrage{funding, spread}
	h := marketDataHandler(&marketDataStore{mockStore: st})
	readers := map[string]base.DepthReader{}
	if bybit != nil {
		readers["bybit"] = bybit
	}
	if okx != nil {
		readers["okx"] = okx
	}
	WithDepthReaders(readers)(h)
	return h
}

func post(t *testing.T, h *Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest("POST", path, strings.NewReader(body)))
	return rec
}

// reply is the data of a request that succeeded.
func reply[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct{ Data T }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Data
}

func fundingRequest(qty, slippage string) string {
	return `{"symbol":"` + sizedBTC + `","long_exchange_id":"bybit","short_exchange_id":"okx",` +
		`"size_type":"quantity","quantity":"` + qty + `","slippage_pct":"` + slippage + `"}`
}

func spreadRequest(size string) string {
	return `{"symbol":"` + sizedBTC + `","buy_exchange_id":"bybit","sell_exchange_id":"okx",` +
		`"position_size":"` + size + `","target_spread_pct":"0"}`
}

const (
	fundingPath = "/v1/arbitrage/funding/simulate"
	spreadPath  = "/v1/arbitrage/spread/simulate"
)

// wantNull checks a nullable figure, "" meaning null.
func wantNull(t *testing.T, name string, got decimal.NullDecimal, want string) {
	t.Helper()
	switch {
	case want == "" && got.Valid:
		t.Errorf("%s = %s, want unknown", name, got.Decimal)
	case want != "" && (!got.Valid || !got.Decimal.Round(6).Equal(dec(want))):
		t.Errorf("%s = %v %s, want %s", name, got.Valid, got.Decimal, want)
	}
}

func TestSimulateFundingWalksBothBooksInAndOut(t *testing.T) {
	bybit, okx := walkedBooks()
	got := reply[domain.SimulationResult](t, post(t, depthHandler(bybit, okx), fundingPath, fundingRequest("2", "0")))

	d := got.Depth
	if d == nil {
		t.Fatalf("no depth: %+v", got.DepthIssues)
	}
	wantDecimal(t, "quantity", d.Quantity, "2")
	for name, tc := range map[string]struct {
		fill                domain.DepthFill
		avg, impact, beyond string
	}{
		"long in":   {d.Long.In, "100.15", "0.15", "0.05"},
		"long out":  {d.Long.Out, "99.85", "0.15", "0.05"},
		"short in":  {d.Short.In, "99.7", "0.3", "0.1"},
		"short out": {d.Short.Out, "100.3", "0.3", "0.1"},
	} {
		wantNull(t, name+" avg", tc.fill.AvgPrice, tc.avg)
		wantNull(t, name+" impact", tc.fill.ImpactPct, tc.impact)
		wantNull(t, name+" beyond the best", tc.fill.BeyondBestPct, tc.beyond)
		if tc.fill.Exhausted {
			t.Errorf("%s: exhausted", name)
		}
	}
	// Sold less bought, over the middle of the two.
	wantNull(t, "entry spread", d.EntrySpreadPct, "-0.450338") // (99.7 - 100.15) / 99.925
	wantNull(t, "exit spread", d.ExitSpreadPct, "-0.449663")   // (99.85 - 100.3) / 100.075
	if d.Long.ExchangeID != "bybit" || d.Short.ExchangeID != "okx" || d.Long.BookTime.IsZero() || d.Short.AgeMs != 0 {
		t.Errorf("legs = %+v, %+v", d.Long, d.Short)
	}
	// What the impacts are measured from: the middle of each book's best prices.
	wantDecimal(t, "long mid", d.Long.Mid, "100")
	wantDecimal(t, "short mid", d.Short.Mid, "100")

	// 200 a leg, the whole impact both ways: (0.15 + 0.3) %. The middles are the
	// same, so there is no gap to charge.
	wantNull(t, "entry depth cost", got.EntryDepthCost, "0.9")
	wantNull(t, "exit depth cost", got.ExitDepthCost, "0.9")
	wantNull(t, "entry cost", got.EntryCost, "0.9")
	wantNull(t, "total cost", got.TotalCost, "1.8")
	if len(got.DepthIssues) != 0 || len(got.HoldSimulation.Rows) == 0 {
		t.Errorf("issues %+v, %d rows", got.DepthIssues, len(got.HoldSimulation.Rows))
	}
	// One read of each book, at 50 levels.
	for name, f := range map[string]*fakeBook{"bybit": bybit, "okx": okx} {
		if !slices.Equal(f.reads(), []int{50}) {
			t.Errorf("%s reads = %v, want one of 50 levels", name, f.reads())
		}
	}
}

// The typed slippage is charged on top of the books, each way.
func TestSimulateAddsTheTypedSlippageToTheBooks(t *testing.T) {
	bybit, okx := walkedBooks()
	got := reply[domain.SimulationResult](t, post(t, depthHandler(bybit, okx), fundingPath, fundingRequest("2", "0.5")))
	wantDecimal(t, "allowance", got.AllowanceCost, "1")
	wantNull(t, "entry cost", got.EntryCost, "1.9")
	wantNull(t, "exit cost", got.ExitCost, "1.9")
	wantNull(t, "total cost", got.TotalCost, "3.8")
}

// shift moves every price of a book by the same amount.
func (f *fakeBook) shift(by string) *fakeBook {
	move := func(levels [][2]string) [][2]string {
		out := make([][2]string, len(levels))
		for i, l := range levels {
			out[i] = [2]string{dec(l[0]).Add(dec(by)).String(), l[1]}
		}
		return out
	}
	f.bids, f.asks = move(f.bids), move(f.asks)
	return f
}

// The gap between the books' middles is charged going in only when the long venue
// is the dearer (issue #202). With no fees and no allowance, what the entry costs
// beyond the impact of the books is that gap: 0.2 on a middle of 100 is 0.2 % of
// 200. When the long venue is the cheaper nothing is charged, as the gap would
// pay for the half widths of the entry.
func TestSimulateFundingChargesTheGapBetweenTheBooksOnlyAgainstTheTrade(t *testing.T) {
	for name, tc := range map[string]struct {
		bybit, okx string // how far each book is moved from 100
		longMid    string
		shortMid   string
		gapCost    string
	}{
		"the long venue the dearer":  {"0.1", "-0.1", "100.1", "99.9", "0.4"},
		"the same middle":            {"0", "0", "100", "100", "0"},
		"the long venue the cheaper": {"-0.1", "0.1", "99.9", "100.1", "0"},
	} {
		t.Run(name, func(t *testing.T) {
			bybit, okx := walkedBooks()
			got := reply[domain.SimulationResult](t, post(t, depthHandler(bybit.shift(tc.bybit), okx.shift(tc.okx)), fundingPath, fundingRequest("2", "0")))
			if got.Depth == nil {
				t.Fatalf("no depth: %+v", got.DepthIssues)
			}
			wantDecimal(t, "long mid", got.Depth.Long.Mid, tc.longMid)
			wantDecimal(t, "short mid", got.Depth.Short.Mid, tc.shortMid)
			if !got.EntryCost.Valid || !got.EntryDepthCost.Valid {
				t.Fatalf("entry cost %v, of the books %v", got.EntryCost, got.EntryDepthCost)
			}
			wantNull(t, "entry cost less the books", decimal.NewNullDecimal(got.EntryCost.Decimal.Sub(got.EntryDepthCost.Decimal)), tc.gapCost)
		})
	}
}

// Both spreads are at the best prices, so the spread simulation charges what
// lies beyond them, both ways: 2 BTC is 200 at the middle of 99 and 101.
func TestSimulateSpreadWalksBothBooks(t *testing.T) {
	bybit, okx := walkedBooks()
	got := reply[domain.SpreadSimulationResult](t, post(t, depthHandler(bybit, okx), spreadPath, spreadRequest("200")))
	if got.Depth == nil {
		t.Fatalf("no depth: %+v", got.DepthIssues)
	}
	wantDecimal(t, "quantity", got.Depth.Quantity, "2")
	wantNull(t, "entry depth cost", got.EntryDepthCost, "0.3")
	wantNull(t, "exit depth cost", got.ExitDepthCost, "0.3")
	wantNull(t, "total cost", got.TotalCost, "0.6")
	wantDecimal(t, "allowance", got.AllowanceCost, "0")
}

// A leg whose levels do not hold the size has no cost that way, and is named.
func TestSimulateWithAnExhaustedLegIsIncomplete(t *testing.T) {
	bybit, okx := walkedBooks()
	okx.asks = okx.asks[:1] // 1 BTC: not enough to buy 2 back
	got := reply[domain.SimulationResult](t, post(t, depthHandler(bybit, okx), fundingPath, fundingRequest("2", "0")))

	if got.Depth == nil || !got.Depth.Short.Out.Exhausted || got.Depth.Short.In.Exhausted {
		t.Fatalf("depth = %+v, want only the short leg's way out exhausted", got.Depth)
	}
	wantNull(t, "avg of what cannot be filled", got.Depth.Short.Out.AvgPrice, "")
	wantNull(t, "impact over", got.Depth.Short.Out.ImpactOverPct, "0.2")
	wantNull(t, "entry cost", got.EntryCost, "0.9")
	wantNull(t, "exit cost", got.ExitCost, "")
	wantNull(t, "total cost", got.TotalCost, "")
	wantNull(t, "break-even", got.BreakevenHours, "")
	wantNull(t, "net", got.HoldSimulation.NetPnlUsd, "")
	if len(got.DepthIssues) != 1 {
		t.Fatalf("issues = %+v, want one", got.DepthIssues)
	}
	issue := got.DepthIssues[0]
	if issue.ExchangeID != "okx" || issue.Side != domain.PositionSideShort || issue.Reason != domain.DepthNotEnoughDepth ||
		!strings.Contains(issue.Message, "coming out") || !strings.Contains(issue.Message, "over 0.2%") {
		t.Errorf("issue = %+v", issue)
	}
}

// A book that cannot be used, or none, gives no depth and no cost, with the leg
// and the reason: a simulation is never made with a made-up book.
func TestSimulateWithoutAUsableBook(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(h *Handler, okx *fakeBook)
		reason string
		says   string
		read   bool // whether bybit's book was read all the same
	}{
		"old": {
			func(_ *Handler, okx *fakeBook) { okx.age = 2 * time.Minute },
			domain.DepthUnusableBook, "stale", true,
		},
		"ahead of the clock": {
			func(_ *Handler, okx *fakeBook) { okx.age = -time.Minute },
			domain.DepthUnusableBook, "future", true,
		},
		"crossed": {
			func(_ *Handler, okx *fakeBook) { okx.bids = [][2]string{{"101", "1"}} },
			domain.DepthUnusableBook, "best bid", true,
		},
		"the venue failed": {
			func(_ *Handler, okx *fakeBook) { okx.err = errors.New("venue says\nno " + strings.Repeat("x", 500)) },
			domain.DepthReadFailed, "venue says no x", true,
		},
		"no reader": {
			func(h *Handler, _ *fakeBook) { delete(h.depthReaders, "okx") },
			domain.DepthNoReader, "no order book", false,
		},
		"no market": {
			func(h *Handler, _ *fakeBook) {
				delete(h.store.(*marketDataStore).markets, marketKey("okx", sizedBTC))
			},
			domain.DepthNoMarket, "not known", false,
		},
		"no contract size": {
			func(h *Handler, _ *fakeBook) {
				st := h.store.(*marketDataStore)
				m := st.markets[marketKey("okx", sizedBTC)]
				m.ContractSize = decimal.Zero
				st.markets[marketKey("okx", sizedBTC)] = m
			},
			domain.DepthNoMarket, "no contract size", false,
		},
		"an inverse contract": {
			func(h *Handler, _ *fakeBook) {
				st := h.store.(*marketDataStore)
				m := st.markets[marketKey("okx", sizedBTC)]
				m.QuoteAsset, m.SettleAsset = "USD", "BTC"
				st.markets[marketKey("okx", sizedBTC)] = m
			},
			domain.DepthNoMarket, "not a linear contract", false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			bybit, okx := walkedBooks()
			h := depthHandler(bybit, okx)
			tc.change(h, okx)
			got := reply[domain.SimulationResult](t, post(t, h, fundingPath, fundingRequest("2", "0.5")))

			if got.Depth != nil {
				t.Errorf("depth = %+v, want none", got.Depth)
			}
			wantNull(t, "entry cost", got.EntryCost, "")
			wantNull(t, "exit cost", got.ExitCost, "")
			wantNull(t, "total cost", got.TotalCost, "")
			wantDecimal(t, "allowance", got.AllowanceCost, "1")
			if len(got.DepthIssues) != 1 || got.DepthIssues[0].ExchangeID != "okx" || got.DepthIssues[0].Reason != tc.reason {
				t.Fatalf("issues = %+v, want one of okx: %s", got.DepthIssues, tc.reason)
			}
			if msg := got.DepthIssues[0].Message; !strings.Contains(msg, tc.says) || len(msg) > 300 {
				t.Errorf("message = %q (%d long), want %q", msg, len(msg), tc.says)
			}
			if read := len(bybit.reads()) > 0; read != tc.read {
				t.Errorf("bybit's book read: %v, want %v", read, tc.read)
			}

			spread := reply[domain.SpreadSimulationResult](t, post(t, h, spreadPath, spreadRequest("200")))
			wantNull(t, "spread's total cost", spread.TotalCost, "")
			wantNull(t, "spread's net", spread.NetPnl, "")
			wantDecimal(t, "spread's gross", spread.GrossPnl, "2")
		})
	}
}

// A size that buys no contract reads no book.
func TestSimulateOfNothingReadsNoBook(t *testing.T) {
	bybit, okx := walkedBooks()
	body := `{"symbol":"` + sizedBTC + `","long_exchange_id":"bybit","short_exchange_id":"okx","position_size":"1"}`
	got := reply[domain.SimulationResult](t, post(t, depthHandler(bybit, okx), fundingPath, body))
	wantNull(t, "total cost", got.TotalCost, "0")
	if got.Depth != nil || len(got.DepthIssues) != 0 || len(bybit.reads())+len(okx.reads()) != 0 {
		t.Errorf("depth %+v, issues %+v, reads %v %v", got.Depth, got.DepthIssues, bybit.reads(), okx.reads())
	}
}

// A script looping over pairs is refused once it has spent the venue's budget,
// and what was refused read nothing.
func TestSimulateRefusesReadsOverTheBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bybit, okx := walkedBooks()
		h := depthHandler(bybit, okx)
		burst := depthBudgets["okx"].burst
		for i := range burst {
			if rec := post(t, h, fundingPath, fundingRequest("2", "0")); rec.Code != http.StatusOK {
				t.Fatalf("request %d: status %d", i, rec.Code)
			}
		}

		for _, path := range []string{fundingPath, spreadPath} {
			body := fundingRequest("2", "0")
			if path == spreadPath {
				body = spreadRequest("200")
			}
			rec := post(t, h, path, body)
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
				t.Fatalf("%s: status %d, Retry-After %q: %s", path, rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
			}
			if resp := decodeResponse(t, rec); resp.Error == nil || resp.Error.Code != "depth_rate_limited" ||
				!strings.Contains(resp.Error.Message, "okx") {
				t.Errorf("error = %+v", resp.Error)
			}
		}
		if len(okx.reads()) != burst || len(bybit.reads()) != burst {
			t.Errorf("reads = %d and %d, want %d each", len(bybit.reads()), len(okx.reads()), burst)
		}

		time.Sleep(time.Second) // two more of okx's
		if rec := post(t, h, fundingPath, fundingRequest("2", "0")); rec.Code != http.StatusOK {
			t.Errorf("after a second: status %d", rec.Code)
		}
	})
}

// A read takes from both venues' budgets or from neither.
func TestBookLimiterTakesFromAllOrNone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l bookLimiter
		for range depthBudgets["okx"].burst {
			if venue, _ := l.take("okx"); venue != "" {
				t.Fatalf("refused %s within the burst", venue)
			}
		}
		venue, wait := l.take("bybit", "okx")
		if venue != "okx" || wait != 500*time.Millisecond {
			t.Fatalf("take = %q, %s; want okx in 500ms", venue, wait)
		}
		// bybit's budget was not spent by the refusal.
		for i := range depthBudgets["bybit"].burst {
			if venue, _ := l.take("bybit"); venue != "" {
				t.Fatalf("read %d of bybit refused", i)
			}
		}
		if venue, _ := l.take("bybit"); venue != "bybit" {
			t.Error("bybit's burst was not the limit")
		}
		// A venue named twice is read twice.
		time.Sleep(time.Hour)
		for range defaultBookBudget.burst / 2 {
			if venue, _ := l.take("elsewhere", "elsewhere"); venue != "" {
				t.Fatal("refused within the burst")
			}
		}
		if venue, _ := l.take("elsewhere", "elsewhere"); venue != "elsewhere" {
			t.Error("a venue named twice was counted once")
		}
	})
}

func preflightRequestOf(qty, portion string) string {
	return `{"symbol":"` + sizedBTC + `","long_exchange_id":"bybit","short_exchange_id":"okx",` +
		`"size_type":"quantity","requested_size":"` + qty + `","portion_size":"` + portion + `"}`
}

const preflightPath = "/v1/positions/preflight-open"

// warningsOf are the warnings about books, by code.
func warningsOf(res openPreflightResponse) map[string][]openPreflightItem {
	out := map[string][]openPreflightItem{}
	for _, w := range res.Warnings {
		if w.Field == "depth" {
			out[w.Code] = append(out[w.Code], w)
		}
	}
	return out
}

func TestPreflightReadsTheBooks(t *testing.T) {
	bybit, okx := walkedBooks()
	res := reply[openPreflightResponse](t, post(t, depthHandler(bybit, okx), preflightPath, preflightRequestOf("2", "")))

	if res.Depth == nil || res.PortionDepth != nil || len(res.DepthIssues) != 0 {
		t.Fatalf("depth %+v, portion %+v, issues %+v", res.Depth, res.PortionDepth, res.DepthIssues)
	}
	wantNull(t, "short in", res.Depth.Short.In.ImpactPct, "0.3")
	// Nothing is above 0.5 %.
	if w := warningsOf(res); len(w) != 0 || !res.CanOpen {
		t.Errorf("warnings %v, can open %v", w, res.CanOpen)
	}
}

// A thin leg warns, at the threshold set, and never changes can_open. A stepped
// open is walked at one portion too, from the same read.
func TestPreflightWarnsOfAThinLeg(t *testing.T) {
	bybit, okx := walkedBooks()
	h := depthHandler(bybit, okx)
	WithDepthWarnImpact(dec("0.2"))(h)
	res := reply[openPreflightResponse](t, post(t, h, preflightPath, preflightRequestOf("2", "0.5")))

	if res.PortionDepth == nil {
		t.Fatal("no depth of a portion")
	}
	wantDecimal(t, "portion", res.PortionDepth.Quantity, "0.5")
	warns := warningsOf(res)
	if len(warns) != 1 || len(warns[domain.WarningThinDepth]) != 1 || !res.CanOpen {
		t.Fatalf("warnings %+v, can open %v; want one thin leg", res.Warnings, res.CanOpen)
	}
	w := warns[domain.WarningThinDepth][0]
	for _, part := range []string{"okx short leg", "whole size of 2", "0.3% going in", "0.3% coming out", "above 0.2%", "one portion of 0.5 it is 0.2% and 0.2%"} {
		if !strings.Contains(w.Message, part) {
			t.Errorf("message %q lacks %q", w.Message, part)
		}
	}
	if w.Exchange != "okx" {
		t.Errorf("exchange = %q", w.Exchange)
	}
	if len(okx.reads()) != 1 || len(bybit.reads()) != 1 {
		t.Errorf("reads = %v and %v, want one each", bybit.reads(), okx.reads())
	}
}

func TestPreflightWarnsOfALegThatCannotBeFilled(t *testing.T) {
	bybit, okx := walkedBooks()
	okx.bids = okx.bids[:1] // 1 BTC of the 2 to sell going in
	res := reply[openPreflightResponse](t, post(t, depthHandler(bybit, okx), preflightPath, preflightRequestOf("2", "")))

	warns := warningsOf(res)
	if len(warns) != 1 || len(warns[domain.WarningDepthExhausted]) != 1 || !res.CanOpen {
		t.Fatalf("warnings %+v, can open %v; want one exhausted leg", res.Warnings, res.CanOpen)
	}
	msg := warns[domain.WarningDepthExhausted][0].Message
	if !strings.Contains(msg, "over 0.2% going in") || !strings.Contains(msg, "cannot fill it") {
		t.Errorf("message = %q", msg)
	}
}

// Without a usable book the preflight says so, warns of nothing and answers as
// it did.
func TestPreflightWithoutAUsableBook(t *testing.T) {
	bybit, okx := walkedBooks()
	okx.age = 2 * time.Minute
	res := reply[openPreflightResponse](t, post(t, depthHandler(bybit, okx), preflightPath, preflightRequestOf("2", "0.5")))

	if res.Depth != nil || res.PortionDepth != nil || !res.CanOpen || len(warningsOf(res)) != 0 {
		t.Errorf("depth %+v, portion %+v, can open %v, warnings %v", res.Depth, res.PortionDepth, res.CanOpen, res.Warnings)
	}
	if len(res.DepthIssues) != 1 || res.DepthIssues[0].Reason != domain.DepthUnusableBook {
		t.Errorf("issues = %+v", res.DepthIssues)
	}
}

func TestPreflightRefusesReadsOverTheBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bybit, okx := walkedBooks()
		h := depthHandler(bybit, okx)
		for range depthBudgets["okx"].burst {
			reply[openPreflightResponse](t, post(t, h, preflightPath, preflightRequestOf("2", "")))
		}
		rec := post(t, h, preflightPath, preflightRequestOf("2", ""))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		if resp := decodeResponse(t, rec); resp.Error == nil || resp.Error.Code != "depth_rate_limited" {
			t.Errorf("error = %+v", resp.Error)
		}
	})
}

// Without WithDepthReaders the books are read by the registry's adapters.
func TestDepthReadersComeFromTheRegistry(t *testing.T) {
	reg := base.NewRegistry()
	reg.Register(readingExchange{evenBook("1000")})
	h := NewHandler(reg, &mockStore{})
	if _, ok := h.depthReader("bybit"); !ok {
		t.Error("the registry's adapter reads no book")
	}
	if _, ok := h.depthReader("okx"); ok {
		t.Error("a reader for a venue that is not registered")
	}
}

// Every registered venue that can be warmed is, once.
func TestWarmDepth(t *testing.T) {
	warmed := make(chan string, 2)
	reg := base.NewRegistry()
	reg.Register(warmingExchange{readingExchange{evenBook("1")}, warmed})
	NewHandler(reg, &mockStore{}).WarmDepth()

	select {
	case id := <-warmed:
		if id != "bybit" {
			t.Errorf("warmed %s", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was warmed")
	}
	NewHandler(nil, &mockStore{}).WarmDepth() // no registry, nothing to do
}

type warmingExchange struct {
	readingExchange
	warmed chan string
}

func (w warmingExchange) WarmDepth() error {
	w.warmed <- w.ID()
	return errors.New("the venue is down") // logged, and read again later
}

// readingExchange is a registered adapter that reads books.
type readingExchange struct{ *fakeBook }

func (readingExchange) ID() string                                       { return "bybit" }
func (readingExchange) Run(context.Context) error                        { return nil }
func (readingExchange) Markets(context.Context) ([]domain.Market, error) { return nil, nil }
func (readingExchange) Tickers(context.Context, []string) (<-chan domain.Ticker, error) {
	return nil, nil
}
func (readingExchange) FundingRates(context.Context) (<-chan domain.FundingRate, error) {
	return nil, nil
}
