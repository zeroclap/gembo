package e2eprivate

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2epublic"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// good is the world's snapshot: one contract that passes every rule.
func good(t *testing.T) Snapshot {
	t.Helper()
	return newWorld().snapshot()
}

func selectOne(t *testing.T, snap Snapshot, want Window) Selection {
	t.Helper()
	return Select(DefaultRules(), snap, "bybit", "okx", want, fakeSymbol)
}

func TestSelectKeepsAMarketThatPassesAndSizesIt(t *testing.T) {
	sel := selectOne(t, good(t), QuietWindow())
	if len(sel.Candidates) != 1 {
		t.Fatalf("got %d candidates, why=%v", len(sel.Candidates), sel.Why)
	}
	c := sel.Candidates[0]
	if !c.BaseQty.Equal(dec("1")) {
		t.Errorf("size %s, want the smallest that both venues take: 1", c.BaseQty)
	}
	for venue, value := range c.Notional {
		if value.LessThan(dec("5.5")) || value.GreaterThan(dec("10")) {
			t.Errorf("%s order is worth %s, want 5.50 to 10", venue, value)
		}
	}
	if len(c.Contracts) != 2 || !c.EstCost.IsPositive() {
		t.Errorf("got %+v", c)
	}
}

func TestSelectRules(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Snapshot)
		want   string
	}{
		{"listed too recently", func(s *Snapshot) {
			s.Venues["okx"][fakeSymbol].Market.ListedAt = s.Now.AddDate(0, 0, -5)
		}, WhyListedAge},
		{"listing date unknown", func(s *Snapshot) { s.Venues["okx"][fakeSymbol].Market.ListedAt = time.Time{} }, WhyListedAge},
		{"no usable quote", func(s *Snapshot) { s.Venues["bybit"][fakeSymbol].Ticker.Usable = false }, WhyQuote},
		{"crossed quote", func(s *Snapshot) {
			v := s.Venues["bybit"][fakeSymbol]
			v.Ticker.Bid = v.Ticker.Ask.Add(dec("1"))
		}, WhyQuote},
		{"volume too low", func(s *Snapshot) { s.Venues["okx"][fakeSymbol].Ticker.Volume24h = dec("100") }, WhyVolume},
		{"spread too wide", func(s *Snapshot) {
			v := s.Venues["bybit"][fakeSymbol]
			v.Ticker.Ask = v.Ticker.Bid.Mul(dec("1.01"))
		}, WhySpread},
		{"prices too far apart", func(s *Snapshot) {
			v := s.Venues["okx"][fakeSymbol]
			v.Ticker.Price, v.Ticker.Bid, v.Ticker.Ask = dec("8.5"), dec("8.499"), dec("8.501")
		}, WhyPriceGap},
		{"settlement too close", func(s *Snapshot) {
			s.Venues["okx"][fakeSymbol].Funding.NextFundingTime = s.Now.Add(5 * time.Minute)
		}, WhyFundingTime},
		{"settlement time unknown", func(s *Snapshot) { s.Venues["okx"][fakeSymbol].Funding.NextFundingTime = time.Time{} }, WhyFundingTime},
		{"interval unknown", func(s *Snapshot) { s.Venues["okx"][fakeSymbol].Funding.IntervalHours = 0 }, WhyFundingTime},
		{"no funding rate", func(s *Snapshot) { s.Venues["okx"][fakeSymbol].Funding = nil }, WhyFundingTime},
		{"not on both venues", func(s *Snapshot) { delete(s.Venues["okx"], fakeSymbol) }, WhyNotOnBoth},
		{"a different class", func(s *Snapshot) { s.Venues["okx"][fakeSymbol].Market.AssetClass = domain.AssetClassTradFi }, WhyNotPairable},
		{"not trading", func(s *Snapshot) {
			s.Venues["okx"][fakeSymbol].Market.TradingStatus = domain.TradingStatusPreMarket
		}, WhyNotPairable},
		{"minimum order too large", func(s *Snapshot) { s.Venues["okx"][fakeSymbol].Market.MinCost = dec("100") }, WhySize},
		{"no amount step", func(s *Snapshot) { s.Venues["okx"][fakeSymbol].Market.AmountStep = decimal.Zero }, WhySize},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snap := good(t)
			tc.change(&snap)
			sel := selectOne(t, snap, QuietWindow())
			if len(sel.Candidates) != 0 || sel.Why[tc.want] == 0 {
				t.Errorf("got %d candidates and why=%v, want none and %q", len(sel.Candidates), sel.Why, tc.want)
			}
		})
	}
}

func TestSelectHonoursTheDenyListAndTheSymbol(t *testing.T) {
	rules := DefaultRules()
	rules.Deny = []string{fakeSymbol}
	if sel := Select(rules, good(t), "bybit", "okx", QuietWindow(), ""); len(sel.Candidates) != 0 || sel.Why[WhyDenied] == 0 {
		t.Errorf("a denied symbol was selected: %+v", sel)
	}
	if sel := Select(DefaultRules(), good(t), "bybit", "okx", QuietWindow(), "OTHER/USDT:USDT"); len(sel.Candidates) != 0 {
		t.Errorf("a symbol that was not asked for was selected: %+v", sel)
	}
}

func TestSelectIsOrderedByCost(t *testing.T) {
	snap := good(t)
	// A second contract at a price whose order is worth more, so costs more.
	for _, v := range []string{"bybit", "okx"} {
		view := *snap.Venues[v][fakeSymbol]
		view.Market.Symbol, view.Ticker.Symbol = "TWO/USDT:USDT", "TWO/USDT:USDT"
		view.Market.NativeID, view.Market.BaseID, view.Market.BaseAsset = "TWOUSDT", "TWO", "TWO"
		p := dec("9.5")
		view.Ticker.Price, view.Ticker.Bid, view.Ticker.Ask = p, p.Sub(dec("0.001")), p.Add(dec("0.001"))
		snap.Venues[v]["TWO/USDT:USDT"] = &view
	}
	sel := Select(DefaultRules(), snap, "bybit", "okx", QuietWindow(), "")
	if len(sel.Candidates) != 2 || sel.Candidates[0].Symbol != fakeSymbol {
		t.Fatalf("got %+v", sel.Candidates)
	}
	if sel.Candidates[0].EstCost.GreaterThan(sel.Candidates[1].EstCost) {
		t.Error("the cheaper market is not first")
	}
}

func TestFundingWindow(t *testing.T) {
	snap := good(t)
	for _, v := range []string{"bybit", "okx"} {
		snap.Venues[v][fakeSymbol].Funding.NextFundingTime = snap.Now.Add(4 * time.Minute)
	}
	want := Window{Funding: true, Min: time.Minute, Max: 5 * time.Minute, Together: 2 * time.Minute}
	if sel := selectOne(t, snap, want); len(sel.Candidates) != 1 {
		t.Errorf("a market settling in 4 minutes was not selected: %v", sel.Why)
	}
	if sel := selectOne(t, snap, QuietWindow()); len(sel.Candidates) != 0 {
		t.Error("a market settling in 4 minutes is quiet")
	}
	snap.Venues["okx"][fakeSymbol].Funding.NextFundingTime = snap.Now.Add(4*time.Minute + 3*time.Minute)
	want.Max = 10 * time.Minute
	if sel := selectOne(t, snap, want); len(sel.Candidates) != 0 || sel.Why[WhyFundingMatch] == 0 {
		t.Errorf("venues settling 3 minutes apart were paired: %v", sel.Why)
	}
	snap.Venues["okx"][fakeSymbol].Funding.NextFundingTime = snap.Now.Add(30 * time.Second)
	if sel := selectOne(t, snap, want); len(sel.Candidates) != 0 {
		t.Error("a settlement 30 seconds away, too soon to open before it, was selected")
	}
}

func TestDirection(t *testing.T) {
	snap := good(t)
	snap.Venues["bybit"][fakeSymbol].Funding.Rate = dec("0.0003")
	snap.Venues["okx"][fakeSymbol].Funding.Rate = dec("0.0001")
	c := selectOne(t, snap, QuietWindow()).Candidates[0]

	long, short := c.Direction(domain.ArbitrageTypeSpread)
	if long.Market.ExchangeID != "bybit" || short.Market.ExchangeID != "okx" {
		t.Errorf("spread: long %s short %s, want long where the price is lower", long.Market.ExchangeID, short.Market.ExchangeID)
	}
	long, short = c.Direction(domain.ArbitrageTypeFunding)
	if long.Market.ExchangeID != "okx" || short.Market.ExchangeID != "bybit" {
		t.Errorf("funding: long %s short %s, want long where the funding rate is lower", long.Market.ExchangeID, short.Market.ExchangeID)
	}
}

func TestApplyDepth(t *testing.T) {
	w := newWorld()
	snap := w.snapshot()
	c := selectOne(t, snap, QuietWindow()).Candidates[0]
	rules := DefaultRules()

	deep := func(venue, symbol string) (base.OrderBook, bool) { return w.book(venue, symbol), true }
	if kept, _ := ApplyDepth(rules, []Candidate{c}, deep); len(kept) != 1 {
		t.Error("a deep book was refused")
	}

	shallow := func(venue, symbol string) (base.OrderBook, bool) {
		b := w.book(venue, symbol)
		for i := range b.Asks {
			b.Asks[i].Amount = dec("5") // $80 resting in all; the rule wants 100 orders' worth, $800
		}
		return b, true
	}
	if kept, why := ApplyDepth(rules, []Candidate{c}, shallow); len(kept) != 0 || why[WhyDepth] != 1 {
		t.Errorf("got %d kept, why=%v, want a shallow ask side refused", len(kept), why)
	}

	none := func(string, string) (base.OrderBook, bool) { return base.OrderBook{}, false }
	if kept, why := ApplyDepth(rules, []Candidate{c}, none); len(kept) != 0 || why[WhyNoBook] != 1 {
		t.Errorf("got %d kept, why=%v, want no book refused", len(kept), why)
	}

	invalid := func(venue, symbol string) (base.OrderBook, bool) {
		b := w.book(venue, symbol)
		b.Bids[0].Price = b.Asks[0].Price.Add(dec("1")) // crossed
		return b, true
	}
	if kept, why := ApplyDepth(rules, []Candidate{c}, invalid); len(kept) != 0 || why[WhyNoBook] != 1 {
		t.Errorf("got %d kept, why=%v, want a crossed book refused", len(kept), why)
	}
}

func TestOrderSizeRespectsTheContractSize(t *testing.T) {
	// OKX-like: a contract is 0.1 of the base asset; both venues must trade the
	// same base quantity, a whole number of steps on each.
	snap := good(t)
	okx := snap.Venues["okx"][fakeSymbol]
	okx.Market.ContractSize = dec("0.1")
	okx.Market.MinAmount = dec("1")
	okx.Market.AmountStep = dec("1")
	sel := selectOne(t, snap, QuietWindow())
	if len(sel.Candidates) != 1 {
		t.Fatalf("why=%v", sel.Why)
	}
	c := sel.Candidates[0]
	if !c.Contracts["okx"].Mul(dec("0.1")).Equal(c.BaseQty) || !c.Contracts["bybit"].Equal(c.BaseQty) {
		t.Errorf("contracts %v do not trade %s of the base asset on both venues", c.Contracts, c.BaseQty)
	}
}

// Hyperliquid's smallest order is worth 10 USDC. With the rules' 10 % over a
// minimum no size fits the ci cap of 10, so nothing is traded there until the
// owner raises the cap (issue #246): DefaultVenues leaves it out for that reason.
func TestNoHyperliquidMarketFitsTheCap(t *testing.T) {
	now := time.Now().UTC()
	market := domain.Market{
		ExchangeID: "hyperliquid", Symbol: fakeSymbol, QuoteAsset: "USDT", SettleAsset: "USDC", MarketType: domain.MarketTypePerpetual,
		TradingStatus: domain.TradingStatusTrading, AssetClass: domain.AssetClassCrypto,
		ContractSize: dec("1"), AmountStep: dec("0.01"), MinAmount: dec("0.01"), MinCost: dec("10"),
	}
	ticker := domain.Ticker{Symbol: fakeSymbol, Price: dec("8"), Bid: dec("7.999"), Ask: dec("8.001"), Volume24h: dec("10000000")}
	snap := Snapshot{Now: now, Venues: map[string]map[string]*VenueView{"hyperliquid": {
		fakeSymbol: {Market: market, Ticker: e2epublic.TickerView{Ticker: ticker, Usable: true}},
	}}}
	rules := DefaultRules()
	if got := SelectOne(rules, snap, "hyperliquid"); len(got) != 0 {
		t.Errorf("%s contracts were chosen under a cap of %s: put the venue back in DefaultVenues", got[0].BaseQty, rules.MaxOrderUSD)
	}
	// Its market also states no listing date, which ReadBook makes up for.
	rules.MaxOrderUSD = dec("12")
	if got := SelectOne(rules, snap, "hyperliquid"); len(got) != 1 || !got[0].BaseQty.Equal(dec("1.38")) {
		t.Errorf("under a cap of 12: %+v, want 1.38 contracts", got)
	}
	if slices.Contains(DefaultSpec().Venues, "hyperliquid") {
		t.Error("a default run trades a venue where nothing fits the cap")
	}
}

type undatedReader struct {
	traded bool
	err    error
	asked  time.Time
}

func (r *undatedReader) FetchOrderBook(context.Context, string, int) (base.OrderBook, error) {
	return base.OrderBook{Symbol: fakeSymbol}, nil
}

func (r *undatedReader) TradedOn(_ context.Context, _ string, day time.Time) (bool, error) {
	r.asked = day
	return r.traded, r.err
}

func TestReadBookChecksTheAgeAVenueDoesNotState(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		reader undatedReader
		ok     bool
	}{
		"traded 30 days ago":   {undatedReader{traded: true}, true},
		"not traded then":      {undatedReader{}, false},
		"it could not be read": {undatedReader{traded: true, err: errors.New("down")}, false},
	} {
		_, err := ReadBook(context.Background(), DefaultRules(), &tc.reader, fakeSymbol, 5, now)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		if want := now.AddDate(0, 0, -30); !tc.reader.asked.Equal(want) {
			t.Errorf("%s: asked about %s, want %s", name, tc.reader.asked, want)
		}
	}
}
