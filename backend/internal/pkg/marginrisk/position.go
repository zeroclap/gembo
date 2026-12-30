package marginrisk

import "github.com/zeroclap/gembo/internal/domain"

// PositionLeg is one leg of a position as it is judged. The API and the risk
// watcher both take it from here, so that they judge a leg the same way.
type PositionLeg struct {
	Leg
	Held         Held
	ExchangeID   string
	CredentialID string
	MarginMode   string
}

// LegOf is the long or short leg of a position, without its quote. side is
// "long" or "short".
func LegOf(p *domain.Position, side string) PositionLeg {
	if side == "short" {
		return PositionLeg{
			Leg: Leg{
				Side: side, LiquidationPrice: p.ShortLiquidationPrice, MarkPrice: p.ShortMarkPrice,
				ReadAt: p.ShortMarginReadAt,
			},
			Held: Held{
				BaseQty: p.ShortFilledBaseQty, Collateral: p.ShortCollateral,
				MaintenanceMargin: p.ShortMaintenanceMargin, Notional: p.ShortNotional,
			},
			ExchangeID: p.ShortExchangeID, CredentialID: p.ShortCredentialID, MarginMode: p.ShortMarginMode,
		}
	}
	return PositionLeg{
		Leg: Leg{
			Side: side, LiquidationPrice: p.LongLiquidationPrice, MarkPrice: p.LongMarkPrice,
			ReadAt: p.LongMarginReadAt,
		},
		Held: Held{
			BaseQty: p.LongFilledBaseQty, Collateral: p.LongCollateral,
			MaintenanceMargin: p.LongMaintenanceMargin, Notional: p.LongNotional,
		},
		ExchangeID: p.LongExchangeID, CredentialID: p.LongCredentialID, MarginMode: p.LongMarginMode,
	}
}

// Quoted puts the side of a quote that would close the leg on it.
func (l *PositionLeg) Quoted(t *domain.Ticker) {
	l.Quote = t.Bid
	if l.Side == "short" {
		l.Quote = t.Ask
	}
}

// Cross says that the leg is on cross margin, which takes no margin of its own.
// WhiteBIT has no other.
func (l PositionLeg) Cross() bool { return l.MarginMode == "cross" || l.ExchangeID == "whitebit" }
