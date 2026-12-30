package domain

import "github.com/shopspring/decimal"

// LegRiskUnknown is why a leg's distance to liquidation cannot be judged.
type LegRiskUnknown string

const (
	LegRiskNeverRead          LegRiskUnknown = "never_read"           // no read of its margin figures
	LegRiskStale              LegRiskUnknown = "stale"                // the last one is too old
	LegRiskNoLiquidationPrice LegRiskUnknown = "no_liquidation_price" // the venue states none
	LegRiskNoPrice            LegRiskUnknown = "no_price"             // no price to measure from
)

// Words says why, for a message.
func (u LegRiskUnknown) Words() string {
	switch u {
	case LegRiskNeverRead:
		return "the venue's figures for the leg have not been read"
	case LegRiskStale:
		return "the venue's figures for the leg are over a minute old"
	case LegRiskNoLiquidationPrice:
		return "the venue states no liquidation price for the leg"
	case LegRiskNoPrice:
		return "there is no price to measure from"
	}
	return "the reason is not known"
}

// LegRisk is how far one leg is from liquidation, worked out when it is served
// and never stored (issue #352). Unknown is never safe: a leg it is set on has no
// distance.
type LegRisk struct {
	// DistancePct is how far the price has to move against the leg to reach its
	// liquidation price, in percent of Price: 0 or less is at or past it.
	DistancePct decimal.NullDecimal `json:"distance_pct"`
	// Price is what it is measured from: the venue's mark or the leg's quote,
	// whichever is nearer the liquidation price.
	Price   decimal.NullDecimal `json:"price"`
	Unknown LegRiskUnknown      `json:"unknown,omitempty"`
}
