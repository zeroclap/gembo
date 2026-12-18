package arbitrage

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var inputsVenues = []string{"bybit", "gate", "okx"}

// inputsOf holds one symbol on three venues, every quote and rate fresh at now.
func inputsOf(now time.Time) *Inputs {
	in := NewInputs(inputsVenues, domain.DefaultQualityPolicy())
	for i, id := range inputsVenues {
		bid := 100 + decimal.NewFromInt(int64(i)).InexactFloat64()
		tk := domain.Ticker{
			ExchangeID: id, Symbol: "BTC/USDT:USDT",
			Price: decimal.NewFromFloat(bid), Bid: decimal.NewFromFloat(bid), Ask: decimal.NewFromFloat(bid + 0.1),
			SourceTime: now.Add(-time.Second), ReceivedAt: now.Add(-time.Second), QuoteReceivedAt: now.Add(-time.Second),
		}
		fr := domain.FundingRate{
			ExchangeID: id, Symbol: "BTC/USDT:USDT", Rate: decimal.NewFromFloat(0.0001 * float64(i+1)),
			IntervalHours: 8, NextFundingTime: now.Add(time.Hour), FetchedAt: now.Add(-time.Second),
		}
		in.Replace(id, []domain.Market{makeMarket(id, "BTC/USDT:USDT")}, []domain.Ticker{tk}, []domain.FundingRate{fr}, now)
	}
	return in
}

func TestSetTickerReportsOnlyAChangeOfTheQuote(t *testing.T) {
	now := time.Now()
	in := inputsOf(now)
	held, _ := in.Ticker("bybit", "BTC/USDT:USDT")

	with := func(f func(*domain.Ticker)) domain.Ticker { n := held; f(&n); return n }
	for _, tc := range []struct {
		name string
		tk   domain.Ticker
		want bool
	}{
		{"the same ticker", held, false},
		{"another last price, volume, change and times", with(func(n *domain.Ticker) {
			n.Price = n.Price.Add(decimal.NewFromInt(1))
			n.Volume24h = decimal.NewFromInt(5)
			n.High24h = decimal.NewFromInt(500)
			n.Change24h = decimal.NewNullDecimal(decimal.NewFromInt(2))
			n.SourceTime = n.SourceTime.Add(time.Second)
			n.ReceivedAt = n.ReceivedAt.Add(time.Second)
			n.QuoteReceivedAt = n.QuoteReceivedAt.Add(time.Second)
			n.UpdatedAt = n.UpdatedAt.Add(time.Second)
		}), false},
		{"a bid", with(func(n *domain.Ticker) { n.Bid = n.Bid.Add(decimal.RequireFromString("0.0001")) }), true},
		{"an ask", with(func(n *domain.Ticker) { n.Ask = n.Ask.Add(decimal.RequireFromString("0.0001")) }), true},
		{"a size at the bid", with(func(n *domain.Ticker) { n.BidQty = decimal.NewNullDecimal(decimal.NewFromInt(1)) }), true},
		{"a size at the ask", with(func(n *domain.Ticker) { n.AskQty = decimal.NewNullDecimal(decimal.NewFromInt(1)) }), true},
		{"a bid that is the same number written another way", with(func(n *domain.Ticker) { n.Bid = decimal.RequireFromString(n.Bid.StringFixed(4)) }), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := inputsOf(now)
			if got := in.SetTicker(tc.tk, now); got != tc.want {
				t.Errorf("SetTicker = %v, want %v", got, tc.want)
			}
			if got, _ := in.Ticker("bybit", "BTC/USDT:USDT"); got.SourceTime != tc.tk.SourceTime || !got.Price.Equal(tc.tk.Price) {
				t.Errorf("the ticker held is not the one set: %+v", got)
			}
		})
	}

	t.Run("a contract not held before", func(t *testing.T) {
		in := inputsOf(now)
		other := held
		other.Symbol = "ETH/USDT:USDT"
		if !in.SetTicker(other, now) {
			t.Error("a ticker that is new is not a change")
		}
	})
	t.Run("a venue that is not held", func(t *testing.T) {
		in := inputsOf(now)
		other := held
		other.ExchangeID = "htx"
		if in.SetTicker(other, now) {
			t.Error("a ticker of a venue the inputs do not hold is a change")
		}
		if _, ok := in.Ticker("htx", other.Symbol); ok {
			t.Error("a ticker of a venue the inputs do not hold was kept")
		}
	})
}

// A quote that aged past its limit and is sent again with the same bid and ask
// and a later time is usable again, which changes what the pairs it is in can be
// (issue #250: they were removed when it aged). It reports a change, and so does
// the same book sent late enough to be unusable.
func TestSetTickerReportsAQuoteThatBecomesUsableOrStopsBeingUsable(t *testing.T) {
	now := time.Now()
	policy := domain.DefaultQualityPolicy()
	in := inputsOf(now)
	held, _ := in.Ticker("bybit", "BTC/USDT:USDT")

	later := now.Add(policy.MaxTickerAge + time.Second)
	if got := in.Aged(now); len(got) != 0 {
		t.Fatalf("Aged took note of %v at the start", got)
	}
	aged := in.Aged(later)
	if !slices.Contains(aged, Venue{"bybit", "BTC/USDT:USDT"}) {
		t.Fatalf("Aged = %v, want bybit's quote among those that aged", aged)
	}

	// The venue sends the same book again, a moment ago by its own clock.
	again := held
	again.SourceTime, again.ReceivedAt, again.QuoteReceivedAt = later, later, later
	if !in.SetTicker(again, later) {
		t.Error("a quote that was past its limit and is fresh again with the same book reports no change")
	}
	// A quote that is fresh and stays so does not.
	again.SourceTime = later.Add(time.Second)
	if in.SetTicker(again, later.Add(time.Second)) {
		t.Error("a quote that was usable and stays usable reports a change")
	}
	// The same book with a time so old that it cannot be used takes the quote out.
	stale := again
	stale.SourceTime = later.Add(-policy.MaxTickerAge - time.Minute)
	if !in.SetTicker(stale, later.Add(time.Second)) {
		t.Error("a quote that was usable and is not reports no change")
	}
}

func TestSetFundingRateReportsARateThatBecomesUsable(t *testing.T) {
	now := time.Now()
	policy := domain.DefaultQualityPolicy()
	in := inputsOf(now)
	held := in.venues["gate"].funding["BTC/USDT:USDT"]

	later := now.Add(policy.MaxFundingAge + time.Second)
	in.Aged(now)
	in.Aged(later)
	again := held
	again.FetchedAt = later
	if !in.SetFundingRate(again, later) {
		t.Error("a rate that was past its limit and is fetched again, unchanged, reports no change")
	}
	again.FetchedAt = later.Add(time.Minute)
	if in.SetFundingRate(again, later.Add(time.Minute)) {
		t.Error("a rate that was usable and stays so reports a change")
	}
}

func TestSetFundingRateReportsOnlyAChangeOfTheRateOrTheSchedule(t *testing.T) {
	now := time.Now()
	held := inputsOf(now).venues["gate"].funding["BTC/USDT:USDT"]
	with := func(f func(*domain.FundingRate)) domain.FundingRate { n := held; f(&n); return n }
	for _, tc := range []struct {
		name string
		fr   domain.FundingRate
		want bool
	}{
		{"the same rate", held, false},
		{"a later fetch and other prices", with(func(n *domain.FundingRate) {
			n.FetchedAt = n.FetchedAt.Add(time.Minute)
			n.UpdatedAt = n.UpdatedAt.Add(time.Minute)
			n.MarkPrice = decimal.NewFromInt(7)
			n.IndexPrice = decimal.NewFromInt(8)
			n.NextFundingRate = decimal.NewFromInt(9)
			n.PreviousFundingRate = decimal.NewFromInt(10)
		}), false},
		{"the rate", with(func(n *domain.FundingRate) { n.Rate = n.Rate.Add(decimal.RequireFromString("0.00001")) }), true},
		{"the interval", with(func(n *domain.FundingRate) { n.IntervalHours = 4 }), true},
		{"the next payment", with(func(n *domain.FundingRate) { n.NextFundingTime = n.NextFundingTime.Add(8 * time.Hour) }), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := inputsOf(now)
			if got := in.SetFundingRate(tc.fr, now); got != tc.want {
				t.Errorf("SetFundingRate = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAgedReportsWhatChangedWithTimeAlone(t *testing.T) {
	now := time.Now()
	in := inputsOf(now)
	p := in.policy

	if got := in.Aged(now); len(got) != 0 {
		t.Fatalf("the first look reports %v", got)
	}
	if got := in.Aged(now.Add(5 * time.Second)); len(got) != 0 {
		t.Fatalf("nothing has aged after 5 s, but %v did", got)
	}

	// Quotes are 1 s old at now: they pass the limit at now+9s. Gate's is renewed.
	gate, _ := in.Ticker("gate", "BTC/USDT:USDT")
	gate.SourceTime = now.Add(8 * time.Second)
	in.SetTicker(gate, now.Add(8*time.Second))
	got := in.Aged(now.Add(p.MaxTickerAge))
	want := []Venue{{"bybit", "BTC/USDT:USDT"}, {"okx", "BTC/USDT:USDT"}}
	if !sameVenues(got, want) {
		t.Errorf("after the limit, Aged = %v, want %v", got, want)
	}
	if got := in.Aged(now.Add(p.MaxTickerAge + time.Second)); len(got) != 0 {
		t.Errorf("an input that aged was reported twice: %v", got)
	}

	// A quote that is renewed is usable again, which is a change too.
	okx, _ := in.Ticker("okx", "BTC/USDT:USDT")
	okx.SourceTime = now.Add(p.MaxTickerAge)
	in.venues["okx"].tickers["BTC/USDT:USDT"] = okx // as a message the worker has not yet judged
	if got := in.Aged(now.Add(p.MaxTickerAge + 2*time.Second)); !sameVenues(got, []Venue{{"okx", "BTC/USDT:USDT"}}) {
		t.Errorf("a quote that is usable again, Aged = %v", got)
	}

	// Funding rates were fetched 1 s before now.
	got = in.Aged(now.Add(p.MaxFundingAge))
	if !slices.Contains(got, Venue{"bybit", "BTC/USDT:USDT"}) || !slices.Contains(got, Venue{"okx", "BTC/USDT:USDT"}) || !slices.Contains(got, Venue{"gate", "BTC/USDT:USDT"}) {
		t.Errorf("funding rates past their limit, Aged = %v, want every venue", got)
	}
}

func TestAgedReportsAPaymentThatCameDueOnce(t *testing.T) {
	now := time.Now()
	in := inputsOf(now)
	fr := in.venues["okx"].funding["BTC/USDT:USDT"]
	fr.NextFundingTime = now.Add(3 * time.Second)
	in.SetFundingRate(fr, now)
	in.Aged(now)

	if got := in.Aged(now.Add(2 * time.Second)); len(got) != 0 {
		t.Fatalf("the payment is not due yet: %v", got)
	}
	if got := in.Aged(now.Add(4 * time.Second)); !sameVenues(got, []Venue{{"okx", "BTC/USDT:USDT"}}) {
		t.Fatalf("the payment is due, Aged = %v", got)
	}
	if got := in.Aged(now.Add(5 * time.Second)); len(got) != 0 {
		t.Fatalf("the payment was reported twice: %v", got)
	}
}

func sameVenues(a, b []Venue) bool {
	cmp := func(x, y Venue) int {
		return strings.Compare(x.Exchange+"|"+x.Symbol, y.Exchange+"|"+y.Symbol)
	}
	a, b = slices.Clone(a), slices.Clone(b)
	slices.SortFunc(a, cmp)
	slices.SortFunc(b, cmp)
	return slices.Equal(a, b)
}

func TestReplaceMakesWhatIsGivenAllThatIsKnownOfAVenue(t *testing.T) {
	now := time.Now()
	in := inputsOf(now)
	in.Replace("okx", nil, nil, nil, now)
	if _, ok := in.Ticker("okx", "BTC/USDT:USDT"); ok {
		t.Error("a venue replaced by nothing still holds its ticker")
	}
	if got := in.Symbols(); !slices.Equal(got, []string{"BTC/USDT:USDT"}) {
		t.Errorf("Symbols = %v, want the symbol the other venues still hold", got)
	}
	in.Replace("htx", nil, nil, nil, now) // not held: no effect, no panic
}

func rowKeys(rows []domain.Arbitrage) []string {
	var out []string
	for _, a := range rows {
		out = append(out, string(a.Type)+"|"+a.ExchangeA+"|"+a.ExchangeB)
	}
	slices.Sort(out)
	return out
}

func TestComputeWorksOutOnlyThePairsOfTheVenuesThatChanged(t *testing.T) {
	now := time.Now()
	in := inputsOf(now)
	funding := NewCalculator(nil, slog.New(slog.DiscardHandler))
	spread := NewSpreadCalculator(nil, slog.New(slog.DiscardHandler))
	const symbol = "BTC/USDT:USDT"

	all := funding.Compute(in, symbol, nil, now, nil)
	if got, want := rowKeys(all), []string{"funding|bybit|gate", "funding|bybit|okx", "funding|gate|okx"}; !slices.Equal(got, want) {
		t.Fatalf("funding rows of every pair = %v, want %v", got, want)
	}
	if got, want := rowKeys(spread.Compute(in, symbol, nil, now, nil)), []string{"spread|bybit|gate", "spread|bybit|okx", "spread|gate|okx"}; !slices.Equal(got, want) {
		t.Fatalf("spread rows of every pair = %v, want %v", got, want)
	}

	touched := Venues{"gate": {}}
	if got, want := rowKeys(funding.Compute(in, symbol, touched, now, nil)), []string{"funding|bybit|gate", "funding|gate|okx"}; !slices.Equal(got, want) {
		t.Errorf("funding rows of the pairs of gate = %v, want %v", got, want)
	}
	if got, want := rowKeys(spread.Compute(in, symbol, touched, now, nil)), []string{"spread|bybit|gate", "spread|gate|okx"}; !slices.Equal(got, want) {
		t.Errorf("spread rows of the pairs of gate = %v, want %v", got, want)
	}
	if got := funding.Compute(in, symbol, Venues{}, now, nil); len(got) != 0 {
		t.Errorf("no venue touched, but %v was worked out", rowKeys(got))
	}

	// What it works out of a pair is what working out every pair gives for it.
	partial := funding.Compute(in, symbol, Venues{"bybit": {}}, now, nil)
	byKey := func(rows []domain.Arbitrage) map[string]string {
		out := map[string]string{}
		for _, a := range rows {
			b, _ := json.Marshal(a)
			out[string(a.Type)+a.ExchangeA+a.ExchangeB] = string(b)
		}
		return out
	}
	full := byKey(all)
	for k, v := range byKey(partial) {
		if full[k] != v {
			t.Errorf("the pair %s worked out alone differs from the one worked out with the others", k)
		}
	}
	for _, a := range all {
		if a.Version == "" || a.OfferKey == "" {
			t.Errorf("%s %s-%s was not identified", a.Type, a.ExchangeA, a.ExchangeB)
		}
	}
}

func TestComputeJudgesWhatIsHeldAtTheTimeItIsAsked(t *testing.T) {
	now := time.Now()
	in := inputsOf(now)
	funding := NewCalculator(nil, slog.New(slog.DiscardHandler))
	spread := NewSpreadCalculator(nil, slog.New(slog.DiscardHandler))
	p := in.policy

	// Nothing changed in the inputs, and the quotes are older than the limit.
	later := now.Add(p.MaxTickerAge + time.Second)
	if got := spread.Compute(in, "BTC/USDT:USDT", nil, later, nil); len(got) != 0 {
		t.Errorf("quotes past the limit still make %v", rowKeys(got))
	}
	// The funding rates are as good as the policy says: a quote renewed makes a
	// pair of the venues whose quotes are fresh.
	for _, id := range []string{"bybit", "okx"} {
		tk, _ := in.Ticker(id, "BTC/USDT:USDT")
		tk.SourceTime = later.Add(-time.Second)
		in.SetTicker(tk, later)
	}
	if got, want := rowKeys(funding.Compute(in, "BTC/USDT:USDT", nil, later, nil)), []string{"funding|bybit|okx"}; !slices.Equal(got, want) {
		t.Errorf("funding rows with two fresh quotes = %v, want %v", got, want)
	}
	// Past the funding limit the rates cannot be paired either.
	if got := funding.Compute(in, "BTC/USDT:USDT", nil, now.Add(p.MaxFundingAge+2*time.Second), nil); len(got) != 0 {
		t.Errorf("rates past the limit still make %v", rowKeys(got))
	}

	// An interval that is not known is not guessed.
	fr := in.venues["bybit"].funding["BTC/USDT:USDT"]
	fr.IntervalHours = 0
	in.SetFundingRate(fr, later)
	if got := funding.Compute(in, "BTC/USDT:USDT", nil, later, nil); len(got) != 0 {
		t.Errorf("a funding rate with no interval still makes %v", rowKeys(got))
	}
}

func TestAPassCountsWhatAComputeLeavesOutAndNoPassCountsNothing(t *testing.T) {
	now := time.Now()
	in := inputsOf(now)
	// Bybit's contract is pre-market: every pair it is in is lost to it.
	m := makeMarket("bybit", "BTC/USDT:USDT")
	m.TradingStatus = domain.TradingStatusPreMarket
	in.venues["bybit"].markets["BTC/USDT:USDT"] = m

	var logs bytes.Buffer
	funding := NewCalculator(nil, slog.New(slog.NewJSONHandler(&logs, nil)))
	const symbol = "BTC/USDT:USDT"

	if got, want := rowKeys(funding.Compute(in, symbol, nil, now, nil)), []string{"funding|gate|okx"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want the one pair with no pre-market contract", got)
	}
	funding.Finish(nil, now) // no pass, nothing to say
	if logs.Len() != 0 {
		t.Fatalf("a compute with no pass logged: %s", logs.String())
	}

	pass := funding.NewPass()
	funding.Compute(in, symbol, nil, now, pass)
	funding.Compute(in, symbol, Venues{"gate": {}}, now, pass) // the pair of bybit and gate again
	funding.Finish(pass, now)
	out := logs.String()
	if !strings.Contains(out, `"exchange":"bybit"`) || !strings.Contains(out, `"reason":"pre_market"`) {
		t.Errorf("the pass reports nothing of the pre-market contract: %s", out)
	}
}

func TestSetMarketsReportsTheSymbolsWhoseMarketChangedAndTouchesNothingElse(t *testing.T) {
	now := time.Now()
	in := inputsOf(now)
	const symbol = "BTC/USDT:USDT"
	if !in.HasMarket("okx", symbol) || in.HasMarket("okx", "ETH/USDT:USDT") || in.HasMarket("htx", symbol) {
		t.Fatal("HasMarket does not say which markets are held")
	}

	same := makeMarket("okx", symbol)
	if got := in.SetMarkets("okx", []domain.Market{same}); len(got) != 0 {
		t.Errorf("the market as it was changed %v", got)
	}
	fee := same
	fee.TakerFee = decimal.RequireFromString("0.001")
	if got := in.SetMarkets("okx", []domain.Market{fee}); !slices.Equal(got, []string{symbol}) {
		t.Errorf("a new fee changed %v, want %s", got, symbol)
	}
	added := makeMarket("okx", "ETH/USDT:USDT")
	if got := in.SetMarkets("okx", []domain.Market{fee, added}); !slices.Equal(got, []string{"ETH/USDT:USDT"}) {
		t.Errorf("a market listed changed %v, want ETH", got)
	}
	if got := in.SetMarkets("okx", []domain.Market{added}); !slices.Equal(got, []string{symbol}) {
		t.Errorf("a market gone changed %v, want %s", got, symbol)
	}
	if in.HasMarket("okx", symbol) || !in.HasMarket("okx", "ETH/USDT:USDT") {
		t.Error("the markets held are not the ones given")
	}

	// Its quotes and rates are as they were.
	if _, ok := in.Ticker("okx", symbol); !ok {
		t.Error("setting markets removed a ticker")
	}
	if _, ok := in.venues["okx"].funding[symbol]; !ok {
		t.Error("setting markets removed a funding rate")
	}
	if got := in.SetMarkets("htx", []domain.Market{same}); got != nil {
		t.Errorf("a venue that is not held changed %v", got)
	}
}
