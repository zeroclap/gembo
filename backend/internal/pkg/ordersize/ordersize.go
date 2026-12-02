// Package ordersize decides whether a venue takes an order of a given size, from
// the limits it reports for the market: the minimum amount, the amount step, the
// minimum cost and the minimum notional.
//
// The owner decided (issue #48) that the server rejects a size that is below
// either venue's minimums, or is not a whole number of steps on both, and says
// which limit failed. It never rounds the size to one that would pass. The
// open-position preflight, position creation, the size route and
// position-manager all call this package, so that they apply the same rule and
// the preflight's can_open agrees with what the server then does.
//
// The one place a quantity is rounded is a size given in money (size_type
// "price"): it has no quantity until it is converted at a price, so Plan floors
// each order to a whole number of steps on both venues, which never trades more
// than was asked for. The result is then checked like any other.
package ordersize

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// Violation codes. Three of them are the codes the open-position preflight has
// always used for the same limit.
const (
	// CodeMinContracts is an order below the market's minimum amount, which the
	// venue states in contracts. A market that states none is held to one step.
	CodeMinContracts = "min_contracts"
	// CodeAmountStep is an order that is not a whole number of amount steps.
	CodeAmountStep = "amount_step"
	// CodeMinCost is an order worth less than the market's minimum cost.
	CodeMinCost = "min_cost"
	// CodeMinNotional is an order worth less than the market's minimum notional.
	CodeMinNotional = "min_notional"
	// CodeUnknownAmountStep is a market whose metadata has no amount step, so
	// whether the order is a whole number of steps cannot be known. It is a
	// violation, not a warning: the venue's library would truncate the amount to
	// its own step, separately on each leg, and the legs would differ.
	CodeUnknownAmountStep = "unknown_amount_step"
	// CodeNoPrice is a market with a minimum cost or notional and no price to
	// value the order at.
	CodeNoPrice = "no_price"
)

// Violation is one limit an order does not meet on one venue.
type Violation struct {
	Code     string `json:"code"`
	Exchange string `json:"exchange"`
	Message  string `json:"message"`
}

// Leg is one side of an order: the market it goes to and the price its value is
// judged at. A zero Price means none is known.
type Leg struct {
	Market domain.Market
	Price  decimal.Decimal
}

// NewLeg pairs a market with the price of its ticker. A nil ticker leaves the
// price unknown.
func NewLeg(m domain.Market, t *domain.Ticker) Leg {
	return Leg{Market: m, Price: PriceOf(t)}
}

// PriceOf returns the price a ticker's market is valued at: the last price, else
// the ask, else the bid. It is zero for a nil ticker or one with no price.
func PriceOf(t *domain.Ticker) decimal.Decimal {
	if t == nil {
		return decimal.Zero
	}
	switch {
	case t.Price.IsPositive():
		return t.Price
	case t.Ask.IsPositive():
		return t.Ask
	case t.Bid.IsPositive():
		return t.Bid
	}
	return decimal.Zero
}

// ContractSize is how much base asset one contract of the market stands for. A
// market that reports none is taken as 1, as everywhere else an order is sized.
func ContractSize(m domain.Market) decimal.Decimal {
	if m.ContractSize.IsPositive() {
		return m.ContractSize
	}
	return decimal.NewFromInt(1)
}

// MinContracts is the smallest order the market takes, in contracts: its
// minimum amount, or one step when it reports none. It is zero when the market
// reports neither.
func MinContracts(m domain.Market) decimal.Decimal {
	if m.MinAmount.IsPositive() {
		return m.MinAmount
	}
	if m.AmountStep.IsPositive() {
		return m.AmountStep
	}
	return decimal.Zero
}

// Check returns every limit that sending baseQty of the base asset to each leg
// would break, leg by leg. Nil means every leg takes the order. Nothing is
// rounded: a size is accepted as it is or refused.
func Check(baseQty decimal.Decimal, legs ...Leg) []Violation {
	var out []Violation
	for _, leg := range legs {
		out = append(out, checkLeg(baseQty, leg)...)
	}
	return out
}

// CheckPlan is Check for each distinct size of an open that goes out in
// portions, so that a last portion smaller than the others is checked too.
func CheckPlan(orders []decimal.Decimal, legs ...Leg) []Violation {
	var out []Violation
	for i, q := range orders {
		seen := false
		for _, earlier := range orders[:i] {
			if earlier.Equal(q) {
				seen = true
				break
			}
		}
		if !seen {
			out = append(out, Check(q, legs...)...)
		}
	}
	return out
}

func checkLeg(baseQty decimal.Decimal, leg Leg) []Violation {
	m := leg.Market
	ex := m.ExchangeID
	cs := ContractSize(m)
	violation := func(code, format string, args ...any) Violation {
		return Violation{Code: code, Exchange: ex, Message: fmt.Sprintf("%s: %s", ex, fmt.Sprintf(format, args...))}
	}

	if !baseQty.IsPositive() {
		return []Violation{violation(CodeMinContracts, "order size %s is not positive", baseQty)}
	}
	contracts := baseQty.Div(cs)

	var out []Violation

	// The step is compared in base units, where a product is exact. The quotient
	// by a contract size such as 3 does not terminate.
	if !m.AmountStep.IsPositive() {
		out = append(out, violation(CodeUnknownAmountStep,
			"market metadata has no amount step, so whether an order of %s is a whole number of steps cannot be checked", baseQty))
	} else if _, rem := baseQty.QuoRem(m.AmountStep.Mul(cs), 0); !rem.IsZero() {
		out = append(out, violation(CodeAmountStep,
			"order of %s contracts (%s base) is not a whole number of amount steps of %s contracts", contracts, baseQty, m.AmountStep))
	}

	if minAmount := MinContracts(m); minAmount.IsPositive() && baseQty.LessThan(minAmount.Mul(cs)) {
		out = append(out, violation(CodeMinContracts,
			"order of %s contracts (%s base) is below the minimum amount of %s contracts", contracts, baseQty, minAmount))
	}

	for _, limit := range []struct {
		code, name string
		value      decimal.Decimal
	}{
		{CodeMinCost, "cost", m.MinCost},
		{CodeMinNotional, "notional", m.MinNotional},
	} {
		if !limit.value.IsPositive() {
			continue
		}
		if !leg.Price.IsPositive() {
			out = append(out, violation(CodeNoPrice,
				"no price to check the minimum %s of %s against", limit.name, limit.value))
			break
		}
		if value := baseQty.Mul(leg.Price); value.LessThan(limit.value) {
			out = append(out, violation(limit.code,
				"order value %s (%s base at %s) is below the minimum %s of %s", value, baseQty, leg.Price, limit.name, limit.value))
		}
	}
	return out
}

// Describe joins the messages of violations into one line.
func Describe(violations []Violation) string {
	msgs := make([]string, len(violations))
	for i, v := range violations {
		msgs[i] = v.Message
	}
	return strings.Join(msgs, "; ")
}

// CommonStep is the smallest base quantity that is a whole number of amount
// steps on every market: the legs of a position are opened for the same
// quantity, so that is the grain a size has to be a multiple of. A market with
// no amount step adds none. It is zero when no market has one.
func CommonStep(markets ...domain.Market) decimal.Decimal {
	step := decimal.Zero
	for _, m := range markets {
		step = LeastCommonMultiple(step, m.AmountStep.Mul(ContractSize(m)))
	}
	return step
}

// FloorToStep returns the largest whole multiple of step at or below qty. A step
// that is not positive, or a quantity that is not, leaves qty as it is.
func FloorToStep(qty, step decimal.Decimal) decimal.Decimal {
	if !step.IsPositive() || !qty.IsPositive() {
		return qty
	}
	whole, _ := qty.QuoRem(step, 0)
	return whole.Mul(step)
}

// Plan returns the base quantity of each order of an open, in the order they go
// out. An open in steps sends portions of portion until total is used up, so its
// last order is whatever is left and can be smaller than the others; an open in
// one piece (steps of 1 or less, or no portion) is a single order of total.
//
// A positive floorTo rounds every order down to a whole multiple of it. Only a
// size given in money needs that (see the package comment): every order is then
// floored on its own, as position-manager sends them, so the orders add up to
// less than total by less than one step each. An order that floors to nothing
// ends the plan, as it would end the open.
func Plan(total, portion decimal.Decimal, steps int, floorTo decimal.Decimal) []decimal.Decimal {
	if steps <= 1 || !portion.IsPositive() {
		return []decimal.Decimal{FloorToStep(total, floorTo)}
	}
	orders := make([]decimal.Decimal, 0, steps)
	remaining := total
	for range steps {
		if !remaining.IsPositive() {
			break
		}
		q := FloorToStep(decimal.Min(portion, remaining), floorTo)
		orders = append(orders, q)
		if !q.IsPositive() {
			break
		}
		remaining = remaining.Sub(q)
	}
	return orders
}

// LeastCommonMultiple returns the smallest positive number that is a whole
// multiple of both a and b. An argument that is not positive is ignored.
func LeastCommonMultiple(a, b decimal.Decimal) decimal.Decimal {
	if !a.IsPositive() {
		return b
	}
	if !b.IsPositive() {
		return a
	}
	// Scaled by the finer of the two exponents, both are integers.
	exp := min(a.Exponent(), b.Exponent())
	x, y := a.Shift(-exp).BigInt(), b.Shift(-exp).BigInt()
	lcm := new(big.Int).Quo(x, new(big.Int).GCD(nil, nil, x, y))
	return decimal.NewFromBigInt(lcm.Mul(lcm, y), exp)
}
