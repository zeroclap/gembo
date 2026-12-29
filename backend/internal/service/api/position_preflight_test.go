package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

const (
	preflightBTC = "BTC/USDT:USDT"
	preflightETH = "ETH/USDT:USDT"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// orderRules are a venue's limits for one market, in the units domain.Market
// uses. Empty means "not reported".
type orderRules struct {
	contractSize, minAmount, amountStep, minCost, minNotional string
}

func (r orderRules) market(exchangeID, symbol string) domain.Market {
	opt := func(s string) decimal.Decimal {
		if s == "" {
			return decimal.Zero
		}
		return dec(s)
	}
	return domain.Market{
		ExchangeID: exchangeID,
		Symbol:     symbol,
		// An ordinary trading crypto contract, a verified instrument: the tests
		// that are not about identity or state open positions on it.
		NativeID:      exchangeID + "-" + symbol,
		AssetClass:    domain.AssetClassCrypto,
		TradingStatus: domain.TradingStatusTrading,
		ContractSize:  opt(r.contractSize),
		MinAmount:     opt(r.minAmount),
		AmountStep:    opt(r.amountStep),
		MinCost:       opt(r.minCost),
		MinNotional:   opt(r.minNotional),
	}
}

// postPreflight sends one preflight request through the HTTP handler, with each
// market quoted at price.
func postPreflight(t *testing.T, markets []domain.Market, price string, req preflightOpenRequest) openPreflightResponse {
	t.Helper()
	st := &mockStore{markets: map[string]domain.Market{}, tickers: map[string]domain.Ticker{}}
	for _, m := range markets {
		key := marketKey(m.ExchangeID, m.Symbol)
		st.markets[key] = m
		st.tickers[key] = domain.Ticker{ExchangeID: m.ExchangeID, Symbol: m.Symbol, Price: dec(price)}
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	httpReq := newAuthRequest("POST", "/v1/positions/preflight-open", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	newTestHandler(newMockPositionStore(), st).ServeHTTP(rec, httpReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("preflight: status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data openPreflightResponse `json:"data"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decode preflight response: %v", err)
	}
	return out.Data
}

func wantDecimal(t *testing.T, name string, got decimal.Decimal, want string) {
	t.Helper()
	if !got.Equal(dec(want)) {
		t.Errorf("%s = %s, want %s", name, got, want)
	}
}

// The limits are those the venues report for BTC and ETH, and the prices are of
// the same order as the market's, so that one contract and one amount step are
// far apart.
func TestDeriveOrderPlanForLeg(t *testing.T) {
	var (
		bybitNoCost = orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001"}
		bybit       = orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "5"}
		binanceCost = orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "50"}
		binance     = orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "50", minNotional: "50"}
		binanceETH  = orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "20", minNotional: "20"}
		okx         = orderRules{contractSize: "0.01", minAmount: "0.01", amountStep: "0.01"}
		gate        = orderRules{contractSize: "0.0001", minAmount: "1", amountStep: "1"}
	)

	tests := []struct {
		name          string
		rules         orderRules
		price         string
		baseQty       string
		wantContracts string
		wantBaseQty   string
		wantNotional  string
	}{
		// A request above every minimum is the answer itself (issue #39).
		{"bybit without a minimum cost", bybitNoCost, "61000", "0.01", "0.01", "0.01", "610"},
		{"bybit with a minimum cost", bybit, "61000", "0.01", "0.01", "0.01", "610"},
		{"binance minimum cost", binanceCost, "61000", "0.01", "0.01", "0.01", "610"},
		{"binance minimum cost and notional", binance, "61000", "0.01", "0.01", "0.01", "610"},
		{"okx", okx, "61000", "0.01", "1", "0.01", "610"},
		{"gate", gate, "61000", "0.01", "100", "0.01", "610"},

		// Below the minimums: the smallest order that reaches all of them.
		{"bybit below minimum amount", bybit, "61000", "0.00001", "0.001", "0.001", "61"},
		{"binance below minimum cost", binance, "61000", "0.0001", "0.001", "0.001", "61"},
		{"binance ETH minimum cost spans several steps", binanceETH, "1700", "0.001", "0.012", "0.012", "20.4"},
		{"okx below minimum amount", okx, "61000", "0.00005", "0.01", "0.0001", "6.1"},
		{"gate below one contract", gate, "61000", "0.00001", "1", "0.0001", "6.1"},
		{
			"minimum amount above one step",
			orderRules{contractSize: "1", minAmount: "1", amountStep: "0.1"},
			"10", "0.2", "1", "1", "10",
		},
		{
			"minimum notional alone",
			orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minNotional: "100"},
			"61000", "0.001", "0.002", "0.002", "122",
		},

		// Between two steps: up to the next one.
		{"request between steps", bybit, "61000", "0.0105", "0.011", "0.011", "671"},
		{"request between steps in contracts", gate, "61000", "0.01005", "101", "0.0101", "616.1"},
		{"price-sized request that does not terminate", binance, "61000", "0.0016393442622951", "0.002", "0.002", "122"},

		// A floor that falls exactly on a step stays on it.
		{"minimum cost exactly on a step", binanceCost, "50000", "0.0001", "0.001", "0.001", "50"},
		{
			"minimum cost exactly on a step, price that is not round",
			orderRules{contractSize: "0.01", amountStep: "0.01", minCost: "0.09"},
			"3", "0.0001", "3", "0.03", "0.09",
		},

		// No amount step reported: nothing to round to, and above all not to a
		// whole contract.
		{
			"unknown step keeps the request",
			orderRules{contractSize: "1", minAmount: "0.001", minCost: "5"},
			"61000", "0.01", "0.01", "0.01", "610",
		},
		{
			"unknown step still reaches the minimum cost",
			orderRules{contractSize: "1", minCost: "5"},
			"3", "1", "1.6666666666666667", "1.6666666666666667", "5.0000000000000001",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := tt.rules.market("venue", preflightBTC)
			contracts, notional, baseQty := deriveOrderPlanForLeg(
				dec(tt.baseQty), m.ContractSize, dec(tt.price), m.MinAmount, m.AmountStep, m.MinCost, m.MinNotional)
			wantDecimal(t, "contracts", contracts, tt.wantContracts)
			wantDecimal(t, "base quantity", baseQty, tt.wantBaseQty)
			wantDecimal(t, "notional", notional, tt.wantNotional)
		})
	}
}

// recordedMarket maps a venue's recorded market as its adapter does. The
// recordings are rewritten by `make test-integration`, so what is asserted on
// them must hold for whatever limits the venue reports.
func recordedMarket(t *testing.T, venue, symbol string) domain.Market {
	t.Helper()
	fx, err := replay.LoadVenueFixtures(venue, filepath.Join("..", "..", "exchanges", venue, "testdata", "fixtures"))
	if err != nil {
		t.Fatalf("load %s recording: %v", venue, err)
	}
	raw, ok := fx.Markets[symbol]
	if !ok {
		t.Fatalf("%s recording has no market %s", venue, symbol)
	}
	m := ccxtutil.MapMarket(raw, venue, time.Now().UTC())
	if !m.AmountStep.IsPositive() {
		t.Fatalf("%s recording %s has no amount step", venue, symbol)
	}
	return m
}

// assertSmallestOrder checks that a leg's required order reaches the request
// and the market's minimums, is a whole number of steps, and that one step less
// would not do.
func assertSmallestOrder(t *testing.T, m domain.Market, leg legOpenPreflight, request decimal.Decimal) {
	t.Helper()
	reaches := func(contracts decimal.Decimal) bool {
		baseQty := contracts.Mul(m.ContractSize)
		notional := baseQty.Mul(leg.Price)
		return baseQty.GreaterThanOrEqual(request) &&
			contracts.GreaterThanOrEqual(m.MinAmount) &&
			notional.GreaterThanOrEqual(m.MinCost) &&
			notional.GreaterThanOrEqual(m.MinNotional)
	}

	got := leg.RequiredContracts
	if !reaches(got) {
		t.Errorf("%s: %s contracts do not reach request %s and the minimums of %+v", m.ExchangeID, got, request, m)
	}
	if !got.Mod(m.AmountStep).IsZero() {
		t.Errorf("%s: %s contracts is not a whole number of steps of %s", m.ExchangeID, got, m.AmountStep)
	}
	if less := got.Sub(m.AmountStep); less.IsPositive() && reaches(less) {
		t.Errorf("%s: %s contracts is not the smallest order, %s would do", m.ExchangeID, got, less)
	}
	wantDecimal(t, m.ExchangeID+" required base quantity", leg.RequiredBaseQty, got.Mul(m.ContractSize).String())
	wantDecimal(t, m.ExchangeID+" required notional", leg.RequiredNotional, leg.RequiredBaseQty.Mul(leg.Price).String())
}

func TestPreflightOpenPosition_RecordedVenueLimits(t *testing.T) {
	venues := []string{"binance", "bybit", "gate", "okx"}
	prices := map[string]string{preflightBTC: "61000", preflightETH: "1700"}
	// Far below every minimum, between two steps, and an ordinary size.
	requests := []string{"0.000001", "0.0105005", "0.25"}

	for symbol, price := range prices {
		for _, long := range venues {
			for _, short := range venues {
				if long == short {
					continue
				}
				for _, requested := range requests {
					t.Run(fmt.Sprintf("%s %s/%s %s", symbol, long, short, requested), func(t *testing.T) {
						longMarket := recordedMarket(t, long, symbol)
						shortMarket := recordedMarket(t, short, symbol)
						res := postPreflight(t, []domain.Market{longMarket, shortMarket}, price, preflightOpenRequest{
							Symbol: symbol, LongExchangeID: long, ShortExchangeID: short,
							SizeType: string(domain.SizeTypeQuantity), RequestedSize: requested,
						})

						assertSmallestOrder(t, longMarket, res.Long, dec(requested))
						assertSmallestOrder(t, shortMarket, res.Short, dec(requested))
						assertCommonOrderQty(t, res, longMarket, shortMarket)
					})
				}
			}
		}
	}
}

// assertCommonOrderQty checks that the position's required quantity is the
// smallest one at or above both legs' that is a whole number of steps on both.
func assertCommonOrderQty(t *testing.T, res openPreflightResponse, long, short domain.Market) {
	t.Helper()
	longStep := long.AmountStep.Mul(long.ContractSize)
	shortStep := short.AmountStep.Mul(short.ContractSize)
	onBoth := func(q decimal.Decimal) bool { return q.Mod(longStep).IsZero() && q.Mod(shortStep).IsZero() }
	floor := decimal.Max(res.Long.RequiredBaseQty, res.Short.RequiredBaseQty)

	got := res.RequiredBaseQty
	if got.LessThan(floor) {
		t.Errorf("required_base_qty %s is below a leg's %s", got, floor)
	}
	if !onBoth(got) {
		t.Errorf("required_base_qty %s is not a whole number of steps of both %s and %s", got, longStep, shortStep)
		return
	}
	coarse := decimal.Max(longStep, shortStep)
	for q := got.Sub(coarse); q.GreaterThanOrEqual(floor); q = q.Sub(coarse) {
		if onBoth(q) {
			t.Errorf("required_base_qty %s is not the smallest, %s would do", got, q)
			return
		}
	}
}

// HTX's smallest order is one contract, whatever the contract holds (issue #49).
// CCXT states it in coins: taken for contracts, it asked for 100 contracts of 100
// DOGE, 100 times too much, and let through a thousandth of a BTC contract.
func TestPreflightOpenPosition_HTXMinimumIsOneContract(t *testing.T) {
	for _, tc := range []struct {
		symbol, price       string
		contractSize        float64
		request             string
		contracts, required string
	}{
		{"DOGE/USDT:USDT", "0.2", 100, "500", "5", "500"},
		{"DOGE/USDT:USDT", "0.2", 100, "1", "1", "100"},
		{"XRP/USDT:USDT", "2", 10, "50", "5", "50"},
		{preflightBTC, "61000", 0.001, "0.0005", "1", "0.001"},
		{preflightBTC, "61000", 0.001, "0.0105", "11", "0.011"},
	} {
		t.Run(tc.symbol+" "+tc.request, func(t *testing.T) {
			yes, one := true, 1.0
			raw := ccxt.MarketInterface{
				Id: new("X-USDT"), Symbol: &tc.symbol, Swap: &yes, Contract: &yes, Active: &yes,
				ContractSize: &tc.contractSize,
				Precision:    ccxt.Precision{Amount: &one},
				// As CCXT 4.5.92 states it: the contract size, in coins.
				Limits: ccxt.Limits{Amount: ccxt.MinMax{Min: &tc.contractSize}},
				Info: map[string]any{
					"contract_status": 1, "create_date": "20201021", "labels": []any{"common"},
					"funding_rate_floor": "-0.02", "funding_rate_cap": "0.02",
				},
			}
			htx := ccxtutil.MapMarket(raw, "htx", time.Now().UTC())
			// The other leg takes any size, so that HTX's limits decide.
			other := orderRules{contractSize: "1", amountStep: "0.0001"}.market("bybit", tc.symbol)
			res := postPreflight(t, []domain.Market{htx, other}, tc.price, preflightOpenRequest{
				Symbol: tc.symbol, LongExchangeID: "htx", ShortExchangeID: "bybit",
				SizeType: string(domain.SizeTypeQuantity), RequestedSize: tc.request,
			})
			wantDecimal(t, "required contracts", res.Long.RequiredContracts, tc.contracts)
			wantDecimal(t, "required base quantity", res.Long.RequiredBaseQty, tc.required)
			wantDecimal(t, "required_base_qty", res.RequiredBaseQty, tc.required)
		})
	}
}

// The two legs can need different quantities and step differently, so that the
// larger of the two is not an order size on the other venue.
func TestPreflightOpenPosition_RequiredQtyIsAnOrderOnBothLegs(t *testing.T) {
	const symbol = "DOGE/USDT:USDT"
	fine := orderRules{contractSize: "1", minAmount: "1", amountStep: "1", minCost: "5"}
	coarse := orderRules{contractSize: "10", minAmount: "1", amountStep: "1"}

	res := postPreflight(t,
		[]domain.Market{fine.market("binance", symbol), coarse.market("okx", symbol)}, "0.1234",
		preflightOpenRequest{
			Symbol: symbol, LongExchangeID: "binance", ShortExchangeID: "okx",
			SizeType: string(domain.SizeTypeQuantity), RequestedSize: "15",
		})

	wantDecimal(t, "long required base quantity", res.Long.RequiredBaseQty, "41")
	wantDecimal(t, "short required base quantity", res.Short.RequiredBaseQty, "20")
	wantDecimal(t, "required_base_qty", res.RequiredBaseQty, "50")
}

// A price-sized request is converted to a base quantity first, and then rounded
// like any other.
func TestPreflightOpenPosition_PriceSized(t *testing.T) {
	rules := orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "50"}
	markets := []domain.Market{rules.market("binance", preflightBTC), rules.market("bybit", preflightBTC)}

	for requested, want := range map[string]string{"610": "0.01", "100": "0.002"} {
		res := postPreflight(t, markets, "61000", preflightOpenRequest{
			Symbol: preflightBTC, LongExchangeID: "binance", ShortExchangeID: "bybit",
			SizeType: string(domain.SizeTypePrice), RequestedSize: requested,
		})
		wantDecimal(t, requested+" USDT: required_base_qty", res.RequiredBaseQty, want)
	}
}

// Markets stored before the amount step was mapped, or by a venue that reports
// none, cannot be checked for a whole number of steps. The server would refuse
// the size, so can_open says so too (issue #48): without a step the venue's
// library would truncate the amount to its own, separately on each leg.
func TestPreflightOpenPosition_UnknownAmountStep(t *testing.T) {
	known := orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "5"}
	unknown := orderRules{contractSize: "1", minAmount: "0.001", minCost: "5"}

	res := postPreflight(t,
		[]domain.Market{known.market("binance", preflightBTC), unknown.market("bybit", preflightBTC)}, "61000",
		preflightOpenRequest{
			Symbol: preflightBTC, LongExchangeID: "binance", ShortExchangeID: "bybit",
			SizeType: string(domain.SizeTypeQuantity), RequestedSize: "0.0105",
		})

	if got := errorItems(res, "unknown_amount_step"); !slices.Equal(got, []string{"bybit"}) {
		t.Errorf("unknown_amount_step errors for %v, want [bybit]; errors %v", got, res.Errors)
	}
	if res.CanOpen {
		t.Errorf("can_open = true; a market with no amount step cannot be checked")
	}
	// What the legs would need is still reported, as before.
	wantDecimal(t, "unknown leg required base quantity", res.Short.RequiredBaseQty, "0.0105")
	wantDecimal(t, "required_base_qty", res.RequiredBaseQty, "0.011")
}

// errorItems lists the exchanges that have an error with this code.
func errorItems(res openPreflightResponse, code string) []string {
	var out []string
	for _, e := range res.Errors {
		if e.Code == code {
			out = append(out, e.Exchange)
		}
	}
	return out
}

// The symbol alone does not make two contracts one instrument (issue #29): ON
// is a stock on Bybit and OKX and a coin on Binance and Gate, and a position
// that is long one and short the other is a bet on two unrelated prices.
func TestPreflightOpenPosition_RejectsUnverifiedInstruments(t *testing.T) {
	const symbol = "ON/USDT:USDT"
	rules := orderRules{contractSize: "1", minAmount: "1", amountStep: "1", minCost: "5"}
	market := func(exchange, nativeID string, class domain.AssetClass) domain.Market {
		m := rules.market(exchange, symbol)
		m.NativeID, m.AssetClass = nativeID, class
		return m
	}
	bybitStock := market("bybit", "ONUSDT", domain.AssetClassTradFi)
	okxStock := market("okx", "ON-USDT-SWAP", domain.AssetClassTradFi)
	binanceCoin := market("binance", "ONUSDT", domain.AssetClassCrypto)
	htx := market("htx", "ON-USDT", domain.AssetClassUnknown)

	tests := []struct {
		name        string
		long, short domain.Market
		wantOpen    bool
	}{
		{"the stock on two venues", bybitStock, okxStock, true},
		{"a stock against a coin", bybitStock, binanceCoin, false},
		{"a coin against a stock", binanceCoin, okxStock, false},
		{"a venue that reports no class", binanceCoin, htx, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := postPreflight(t, []domain.Market{tt.long, tt.short}, "71", preflightOpenRequest{
				Symbol: symbol, LongExchangeID: tt.long.ExchangeID, ShortExchangeID: tt.short.ExchangeID,
				SizeType: string(domain.SizeTypeQuantity), RequestedSize: "10",
			})
			if res.CanOpen != tt.wantOpen {
				t.Fatalf("can_open = %v, want %v; errors %v", res.CanOpen, tt.wantOpen, res.Errors)
			}
			var codes []string
			for _, e := range res.Errors {
				codes = append(codes, e.Code)
			}
			if got := slices.Contains(codes, "unverified_instrument"); got == tt.wantOpen {
				t.Errorf("error codes %v: unverified_instrument present = %v, want %v", codes, got, !tt.wantOpen)
			}
		})
	}
}

// A contract that is not an ordinary trading one is not a position to open
// (issue #50): the symbol and the class can be right and the contract still be
// settling, or pre-market with a price that nothing anchors. Both legs are
// checked, and a venue that reports no state is not trusted.
func TestPreflightOpenPosition_RejectsContractsThatAreNotTrading(t *testing.T) {
	rules := orderRules{contractSize: "1", minAmount: "1", amountStep: "1", minCost: "5"}
	market := func(exchange string, status domain.TradingStatus, native string) domain.Market {
		m := rules.market(exchange, preflightBTC)
		m.TradingStatus, m.NativeStatus = status, native
		return m
	}
	trading := func(exchange string) domain.Market { return market(exchange, domain.TradingStatusTrading, "TRADING") }

	tests := []struct {
		name        string
		long, short domain.Market
		wantOpen    bool
		wantReason  string
	}{
		{"both trading", trading("bybit"), trading("okx"), true, ""},
		{"long leg pre-market", market("okx", domain.TradingStatusPreMarket, "live"), trading("binance"), false, "pre_market"},
		{"short leg pre-market", trading("binance"), market("gate", domain.TradingStatusPreMarket, "trading"), false, "pre_market"},
		{"long leg settling", market("binance", domain.TradingStatusNotTrading, "SETTLING"), trading("bybit"), false, "not_trading"},
		{"short leg suspended", trading("bybit"), market("okx", domain.TradingStatusNotTrading, "suspend"), false, "not_trading"},
		{"a venue that reports no state", trading("bybit"), market("htx", domain.TradingStatusUnknown, ""), false, "unknown_trading_status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := postPreflight(t, []domain.Market{tt.long, tt.short}, "50000", preflightOpenRequest{
				Symbol: preflightBTC, LongExchangeID: tt.long.ExchangeID, ShortExchangeID: tt.short.ExchangeID,
				SizeType: string(domain.SizeTypeQuantity), RequestedSize: "1",
			})
			if res.CanOpen != tt.wantOpen {
				t.Fatalf("can_open = %v, want %v; errors %v", res.CanOpen, tt.wantOpen, res.Errors)
			}
			var found *openPreflightItem
			for i := range res.Errors {
				if res.Errors[i].Code == "contract_not_tradable" {
					found = &res.Errors[i]
				}
			}
			if tt.wantOpen {
				if found != nil {
					t.Errorf("a trading pair got %+v", *found)
				}
				return
			}
			if found == nil {
				t.Fatalf("errors %v: no contract_not_tradable", res.Errors)
			}
			if !strings.Contains(found.Message, tt.wantReason) {
				t.Errorf("message %q does not name the reason %q", found.Message, tt.wantReason)
			}
			if slices.ContainsFunc(res.Errors, func(e openPreflightItem) bool { return e.Code == "unverified_instrument" }) {
				t.Errorf("errors %v: a state failure must not also read as an identity failure", res.Errors)
			}
		})
	}
}

// With no minimum reported, the smallest order is one step, not one contract.
func TestPreflightOpenPosition_NoMinimumAmountFallsBackToStep(t *testing.T) {
	rules := orderRules{contractSize: "0.01", amountStep: "0.1"}
	markets := []domain.Market{rules.market("gate", preflightETH), rules.market("okx", preflightETH)}

	res := postPreflight(t, markets, "1700", preflightOpenRequest{
		Symbol: preflightETH, LongExchangeID: "gate", ShortExchangeID: "okx",
		SizeType: string(domain.SizeTypeQuantity), RequestedSize: "0.005", // half a contract
	})

	wantDecimal(t, "min_contracts", res.Long.MinContracts, "0.1")
	wantDecimal(t, "required_base_qty", res.RequiredBaseQty, "0.005")
	if !res.CanOpen {
		t.Errorf("can_open = false, errors %v", res.Errors)
	}
}
