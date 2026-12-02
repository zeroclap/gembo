package ordersize

import (
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// rules are one market's limits, in the units domain.Market uses. Empty means
// "not reported".
type rules struct {
	contractSize, minAmount, amountStep, minCost, minNotional string
}

func (r rules) market(exchangeID string) domain.Market {
	opt := func(s string) decimal.Decimal {
		if s == "" {
			return decimal.Zero
		}
		return dec(s)
	}
	return domain.Market{
		ExchangeID:   exchangeID,
		Symbol:       "BTC/USDT:USDT",
		ContractSize: opt(r.contractSize),
		MinAmount:    opt(r.minAmount),
		AmountStep:   opt(r.amountStep),
		MinCost:      opt(r.minCost),
		MinNotional:  opt(r.minNotional),
	}
}

func (r rules) leg(exchangeID, price string) Leg {
	l := Leg{Market: r.market(exchangeID)}
	if price != "" {
		l.Price = dec(price)
	}
	return l
}

// codes lists the violations as "exchange:code", in order.
func codes(vs []Violation) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.Exchange + ":" + v.Code
	}
	return out
}

func wantDecimal(t *testing.T, name string, got decimal.Decimal, want string) {
	t.Helper()
	if !got.Equal(dec(want)) {
		t.Errorf("%s = %s, want %s", name, got, want)
	}
}

var (
	// What Binance and OKX report for BTC: the venue pair of the evidence in
	// issue #48, where 0.0105 BTC is taken by OKX as 1.05 contracts.
	binanceBTC = rules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "100", minNotional: "100"}
	okxBTC     = rules{contractSize: "0.01", minAmount: "0.01", amountStep: "0.01"}
	bybitBTC   = rules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "5"}
	// A venue that takes whole contracts of 0.01 BTC only (Gate steps by whole
	// contracts of 0.0001 BTC): a step as coarse as any in the recordings.
	wholeContractBTC = rules{contractSize: "0.01", minAmount: "1", amountStep: "1"}
)

func TestCheck(t *testing.T) {
	tests := []struct {
		name string
		qty  string
		legs []Leg
		want []string
	}{
		{"on the step on both venues", "0.01",
			[]Leg{binanceBTC.leg("binance", "61000"), okxBTC.leg("okx", "61000")}, nil},

		// The evidence of issue #48: Binance would truncate 0.0105 to 0.01, and
		// OKX would keep it, so the legs would differ by 0.0005 BTC.
		{"off the step on one venue", "0.0105",
			[]Leg{binanceBTC.leg("binance", "61000"), okxBTC.leg("okx", "61000")}, []string{"binance:amount_step"}},
		{"off the step on both", "0.00105",
			[]Leg{binanceBTC.leg("binance", "61000"), okxBTC.leg("okx", "61000")},
			[]string{"binance:amount_step", "binance:min_cost", "binance:min_notional", "okx:amount_step"}},

		{"below the minimum amount", "0.0005",
			[]Leg{bybitBTC.leg("bybit", "61000")}, []string{"bybit:amount_step", "bybit:min_contracts"}},
		{"below the minimum cost only", "0.001",
			[]Leg{bybitBTC.leg("bybit", "1000")}, []string{"bybit:min_cost"}},
		{"below the minimum cost and notional", "0.001",
			[]Leg{binanceBTC.leg("binance", "61000")}, []string{"binance:min_cost", "binance:min_notional"}},

		// Exactly on a limit is an order the venue takes.
		{"exactly the minimum amount", "0.001", []Leg{rules{contractSize: "1", minAmount: "0.001", amountStep: "0.001"}.leg("v", "")}, nil},
		{"exactly the minimum cost", "0.001", []Leg{bybitBTC.leg("bybit", "5000")}, nil},

		// OKX counts in contracts of 0.01 BTC and steps by a hundredth of one, so
		// 0.0105 BTC is 1.05 contracts and fine there.
		{"okx takes a fraction of a contract", "0.0105", []Leg{okxBTC.leg("okx", "")}, nil},
		{"okx below its step", "0.00005", []Leg{okxBTC.leg("okx", "")}, []string{"okx:amount_step", "okx:min_contracts"}},

		// A venue that takes whole contracts only.
		{"one contract", "0.01", []Leg{wholeContractBTC.leg("gate", "")}, nil},
		{"half a contract", "0.005", []Leg{wholeContractBTC.leg("gate", "")}, []string{"gate:amount_step", "gate:min_contracts"}},
		{"a contract and a bit", "0.0101", []Leg{wholeContractBTC.leg("gate", "")}, []string{"gate:amount_step"}},

		// A contract size that does not divide an order into a terminating
		// number of contracts: the step is compared in base units.
		{"contract of 3, whole contract", "3", []Leg{rules{contractSize: "3", amountStep: "1"}.leg("v", "")}, nil},
		{"contract of 3, one third of one", "1", []Leg{rules{contractSize: "3", amountStep: "1"}.leg("v", "")}, []string{"v:amount_step", "v:min_contracts"}},

		// A market that reports no contract size is taken to have a contract of 1.
		{"no contract size", "0.5", []Leg{rules{amountStep: "0.5"}.leg("v", "")}, nil},

		{"unknown step", "0.0105",
			[]Leg{rules{contractSize: "1", minAmount: "0.001"}.leg("v", "")}, []string{"v:unknown_amount_step"}},
		{"no minimum and no step", "0.0105", []Leg{rules{contractSize: "1"}.leg("v", "")}, []string{"v:unknown_amount_step"}},

		{"minimum cost with no price", "1", []Leg{bybitBTC.leg("bybit", "")}, []string{"bybit:no_price"}},
		{"no price needed without a minimum value", "0.01", []Leg{okxBTC.leg("okx", "")}, nil},

		{"zero", "0", []Leg{okxBTC.leg("okx", "61000")}, []string{"okx:min_contracts"}},
		{"negative", "-0.01", []Leg{okxBTC.leg("okx", "61000")}, []string{"okx:min_contracts"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := codes(Check(dec(tt.qty), tt.legs...))
			if !slices.Equal(got, tt.want) {
				t.Errorf("Check(%s) = %v, want %v", tt.qty, got, tt.want)
			}
		})
	}
}

// The message says which limit failed, and by how much.
func TestCheck_MessageNamesTheLimit(t *testing.T) {
	vs := Check(dec("0.0105"), binanceBTC.leg("binance", "61000"))
	if len(vs) != 1 {
		t.Fatalf("got %d violations, want 1: %v", len(vs), vs)
	}
	for _, want := range []string{"binance", "0.0105", "amount step", "0.001"} {
		if !strings.Contains(vs[0].Message, want) {
			t.Errorf("message %q does not mention %q", vs[0].Message, want)
		}
	}

	vs = Check(dec("0.001"), bybitBTC.leg("bybit", "1000"))
	if len(vs) != 1 || vs[0].Code != CodeMinCost || !strings.Contains(vs[0].Message, "minimum cost of 5") {
		t.Errorf("minimum cost violation = %+v", vs)
	}
}

func TestCheckPlan_ChecksEachDistinctSizeOnce(t *testing.T) {
	legs := []Leg{wholeContractBTC.leg("gate", "61000")}

	// Three portions of 0.01 and a last one of 0.005: only the last fails, and
	// the repeated portion is not reported three times.
	orders := []decimal.Decimal{dec("0.01"), dec("0.01"), dec("0.01"), dec("0.005")}
	got := codes(CheckPlan(orders, legs...))
	if want := []string{"gate:amount_step", "gate:min_contracts"}; !slices.Equal(got, want) {
		t.Errorf("CheckPlan = %v, want %v", got, want)
	}

	bad := []decimal.Decimal{dec("0.005"), dec("0.005")}
	if got := CheckPlan(bad, legs...); len(got) != 2 {
		t.Errorf("a repeated bad size is reported %d times, want 2 (once per limit): %v", len(got), got)
	}

	if got := CheckPlan(nil, legs...); got != nil {
		t.Errorf("CheckPlan(nil) = %v, want nil", got)
	}
}

func TestCommonStep(t *testing.T) {
	binance, okx := binanceBTC.market("binance"), okxBTC.market("okx")
	gate := rules{contractSize: "0.0001", amountStep: "1"}.market("gate")
	unknown := rules{contractSize: "1"}.market("v")

	tests := []struct {
		name    string
		markets []domain.Market
		want    string
	}{
		{"binance and okx", []domain.Market{binance, okx}, "0.001"},
		{"okx and gate", []domain.Market{okx, gate}, "0.0001"},
		{"a leg with no step adds none", []domain.Market{binance, unknown}, "0.001"},
		{"no step on any leg", []domain.Market{unknown, unknown}, "0"},
		{"none", nil, "0"},
		{"coprime steps", []domain.Market{
			rules{contractSize: "1", amountStep: "0.3"}.market("a"),
			rules{contractSize: "1", amountStep: "0.5"}.market("b"),
		}, "1.5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantDecimal(t, "common step", CommonStep(tt.markets...), tt.want)
		})
	}
}

// A size that is a whole number of the common step is a whole number of steps on
// every leg, and a check of it passes the step test everywhere.
func TestCommonStep_MultiplesPassEveryLegsStepCheck(t *testing.T) {
	legs := []Leg{
		rules{contractSize: "1", amountStep: "0.3"}.leg("a", ""),
		rules{contractSize: "0.1", amountStep: "5"}.leg("b", ""),
	}
	step := CommonStep(legs[0].Market, legs[1].Market)
	wantDecimal(t, "common step", step, "1.5")
	for _, n := range []int64{1, 2, 7} {
		q := step.Mul(decimal.NewFromInt(n))
		for _, v := range Check(q, legs...) {
			if v.Code == CodeAmountStep {
				t.Errorf("%s is a multiple of the common step %s but fails: %s", q, step, v.Message)
			}
		}
	}
}

func TestFloorToStep(t *testing.T) {
	tests := []struct{ qty, step, want string }{
		{"0.0105", "0.001", "0.01"},
		{"0.0100", "0.001", "0.01"},
		{"0.0009", "0.001", "0"},
		{"1.6393442622950819672", "0.001", "1.639"},
		{"5.88", "1", "5"},
		{"0.0105", "0", "0.0105"},
		{"0", "0.001", "0"},
		{"-0.5", "0.1", "-0.5"},
	}
	for _, tt := range tests {
		wantDecimal(t, "floor("+tt.qty+", "+tt.step+")", FloorToStep(dec(tt.qty), dec(tt.step)), tt.want)
	}
}

func TestPlan(t *testing.T) {
	tests := []struct {
		name           string
		total, portion string
		steps          int
		floorTo        string
		want           []string
	}{
		{"one piece", "0.01", "0", 1, "", []string{"0.01"}},
		{"one step with a portion is still one piece", "0.01", "0.01", 1, "", []string{"0.01"}},
		{"portions that divide the total", "1", "0.5", 2, "", []string{"0.5", "0.5"}},
		{"a last portion that is what is left", "1", "0.4", 3, "", []string{"0.4", "0.4", "0.2"}},
		{"a portion as large as the total", "1", "1", 1, "", []string{"1"}},

		// A size in money is floored order by order.
		{"one piece floored", "0.0164", "0", 1, "0.001", []string{"0.016"}},
		{"portions floored on their own", "5.88", "2.94", 2, "1", []string{"2", "2"}},
		{"a last portion that floors to nothing", "2.7", "1.3", 3, "1", []string{"1", "1", "0"}},
		{"floor of zero total", "0.0004", "0", 1, "0.001", []string{"0"}},

		// More steps than the total needs: no order is sent for nothing.
		{"steps beyond the total", "1", "0.5", 4, "", []string{"0.5", "0.5"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			floor := decimal.Zero
			if tt.floorTo != "" {
				floor = dec(tt.floorTo)
			}
			got := Plan(dec(tt.total), dec(tt.portion), tt.steps, floor)
			if len(got) != len(tt.want) {
				t.Fatalf("Plan = %v, want %v", got, tt.want)
			}
			for i, w := range tt.want {
				wantDecimal(t, "order", got[i], w)
			}
		})
	}
}

// Whatever the sizes, an unfloored plan sends exactly the total and a floored
// one never sends more than it.
func TestPlan_NeverSendsMoreThanTheTotal(t *testing.T) {
	for _, total := range []string{"1.1", "0.7", "10.4", "0.0105", "3"} {
		for _, portion := range []string{"0.1", "0.3", "2.6", "1", "0.0035"} {
			for _, floorTo := range []string{"", "0.5", "0.001"} {
				tot, por := dec(total), dec(portion)
				if por.GreaterThan(tot) {
					continue
				}
				steps := int(tot.Div(por).Ceil().IntPart())
				floor := decimal.Zero
				if floorTo != "" {
					floor = dec(floorTo)
				}
				sum := decimal.Zero
				for _, q := range Plan(tot, por, steps, floor) {
					sum = sum.Add(q)
					if q.GreaterThan(por) {
						t.Errorf("Plan(%s, %s, floor %q): an order of %s exceeds the portion", total, portion, floorTo, q)
					}
				}
				if sum.GreaterThan(tot) {
					t.Errorf("Plan(%s, %s, floor %q) sends %s, more than the total", total, portion, floorTo, sum)
				}
				if floorTo == "" && !sum.Equal(tot) {
					t.Errorf("Plan(%s, %s) sends %s, want the whole total", total, portion, sum)
				}
			}
		}
	}
}

func TestPriceOf(t *testing.T) {
	tests := []struct {
		name   string
		ticker *domain.Ticker
		want   string
	}{
		{"nil", nil, "0"},
		{"last price first", &domain.Ticker{Price: dec("10"), Ask: dec("11"), Bid: dec("9")}, "10"},
		{"ask when there is no last", &domain.Ticker{Ask: dec("11"), Bid: dec("9")}, "11"},
		{"bid when there is only a bid", &domain.Ticker{Bid: dec("9")}, "9"},
		{"empty", &domain.Ticker{}, "0"},
	}
	for _, tt := range tests {
		wantDecimal(t, tt.name, PriceOf(tt.ticker), tt.want)
	}
	if got := NewLeg(okxBTC.market("okx"), &domain.Ticker{Price: dec("5")}).Price; !got.Equal(dec("5")) {
		t.Errorf("NewLeg price = %s, want 5", got)
	}
}

func TestMinContracts(t *testing.T) {
	wantDecimal(t, "minimum amount", MinContracts(rules{minAmount: "0.5", amountStep: "0.1"}.market("v")), "0.5")
	wantDecimal(t, "one step when none is reported", MinContracts(rules{amountStep: "0.1"}.market("v")), "0.1")
	wantDecimal(t, "none known", MinContracts(rules{}.market("v")), "0")
}

func TestLeastCommonMultiple(t *testing.T) {
	tests := []struct{ a, b, want string }{
		{"0.001", "0.0001", "0.001"},
		{"1", "10", "10"},
		{"0.3", "0.5", "1.5"},
		{"0.04", "0.06", "0.12"},
		{"100", "0.5", "100"},
		{"0.01", "0.01", "0.01"},
		{"0", "0.01", "0.01"},
		{"0.01", "0", "0.01"},
		{"0", "0", "0"},
	}
	for _, tt := range tests {
		wantDecimal(t, "lcm("+tt.a+", "+tt.b+")", LeastCommonMultiple(dec(tt.a), dec(tt.b)), tt.want)
	}
	// Steps as an exchange adapter builds them, with a positive decimal exponent.
	wantDecimal(t, "lcm(1e2, 0.5)", LeastCommonMultiple(decimal.New(1, 2), dec("0.5")), "100")
}
