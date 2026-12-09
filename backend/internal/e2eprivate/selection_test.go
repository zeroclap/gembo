package e2eprivate

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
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

func TestRestingSumsTheBandOnOneSideInContracts(t *testing.T) {
	bids := []base.BookLevel{
		{Price: dec("100"), Amount: dec("2")},
		{Price: dec("99.95"), Amount: dec("3")}, // within 0.1% of 100
		{Price: dec("99.5"), Amount: dec("50")}, // outside
	}
	// 1 contract = 0.5 of the base asset: (100*2 + 99.95*3) * 0.5
	got := Resting(bids, dec("0.1"), true, dec("0.5"))
	if want := dec("100").Mul(dec("2")).Add(dec("99.95").Mul(dec("3"))).Mul(dec("0.5")); !got.Equal(want) {
		t.Errorf("got %s, want %s", got, want)
	}
	asks := []base.BookLevel{{Price: dec("100"), Amount: dec("1")}, {Price: dec("100.05"), Amount: dec("1")}, {Price: dec("101"), Amount: dec("9")}}
	if got := Resting(asks, dec("0.1"), false, dec("1")); !got.Equal(dec("200.05")) {
		t.Errorf("asks: got %s, want 200.05", got)
	}
	if got := Resting(nil, dec("0.1"), true, dec("1")); !got.IsZero() {
		t.Errorf("an empty book rests %s", got)
	}
	// A level on the wrong side of the best price is not resting liquidity.
	if got := Resting([]base.BookLevel{{Price: dec("100"), Amount: dec("1")}, {Price: dec("100.01"), Amount: dec("1")}}, dec("0.1"), true, dec("1")); !got.Equal(dec("100")) {
		t.Errorf("a bid above the best was counted: %s", got)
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
