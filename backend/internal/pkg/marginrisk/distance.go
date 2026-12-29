package marginrisk

import (
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// MaxFiguresAge is how old a leg's margin figures may be for its distance to be
// judged. The position feed reads every open position about every 15 s.
const MaxFiguresAge = time.Minute

var hundred = decimal.NewFromInt(100)

// Leg is what is known of one leg. A figure that is not known is zero.
type Leg struct {
	Side             string // "long" or "short"
	LiquidationPrice decimal.Decimal
	MarkPrice        decimal.Decimal // as the venue stated it at ReadAt
	ReadAt           *time.Time      // when the venue's figures were read
	Quote            decimal.Decimal // a usable best bid of a long leg, or ask of a short one, now
}

// Price is the price a leg is judged at: the venue's mark or the quote,
// whichever is nearer liquidation, the lower for a long leg and the higher for a
// short one. It is null with neither.
func (l Leg) Price() decimal.NullDecimal {
	var out decimal.NullDecimal
	for _, p := range []decimal.Decimal{l.MarkPrice, l.Quote} {
		if !p.IsPositive() {
			continue
		}
		if !out.Valid || (l.Side == "long" && p.LessThan(out.Decimal)) || (l.Side == "short" && p.GreaterThan(out.Decimal)) {
			out = decimal.NewNullDecimal(p)
		}
	}
	return out
}

// Judge is how far a leg is from liquidation at now, or why that is not known.
func Judge(l Leg, now time.Time) domain.LegRisk {
	risk := domain.LegRisk{Price: l.Price()}
	switch {
	case l.ReadAt == nil:
		risk.Unknown = domain.LegRiskNeverRead
	case now.Sub(*l.ReadAt) > MaxFiguresAge:
		risk.Unknown = domain.LegRiskStale
	case !l.LiquidationPrice.IsPositive():
		risk.Unknown = domain.LegRiskNoLiquidationPrice
	case !risk.Price.Valid:
		risk.Unknown = domain.LegRiskNoPrice
	default:
		risk.DistancePct = decimal.NewNullDecimal(DistanceTo(l.Side, risk.Price.Decimal, l.LiquidationPrice))
	}
	return risk
}

// DistanceTo is the move of price against a leg that reaches its liquidation
// price, in percent of price, which is positive.
func DistanceTo(side string, price, liquidationPrice decimal.Decimal) decimal.Decimal {
	gap := price.Sub(liquidationPrice)
	if side == "short" {
		gap = gap.Neg()
	}
	return gap.Mul(hundred).DivRound(price, 2)
}
