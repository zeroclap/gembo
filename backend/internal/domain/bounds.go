package domain

import (
	"fmt"
	"strconv"
	"time"
)

// OfferShortfall is the first bound of a deal that an opportunity does not meet.
// Field is the field of the request that states the bound, Have what was read
// and Want what is required.
type OfferShortfall struct {
	Code    string
	Field   string
	Message string
	Have    string
	Want    string
}

// Shortfall holds the bounds against a, as read at now, and returns the first
// that is not met, nil when all are. A figure that is not known does not meet a
// bound. The API decides an open with it (issue #209) and position-manager an
// armed entry (issue #216), so that the two answer the same way.
func (b DealBounds) Shortfall(a Arbitrage, now time.Time) *OfferShortfall {
	if b.MaxOfferAgeMs > 0 {
		const field = "max_offer_age_ms"
		most := time.Duration(b.MaxOfferAgeMs) * time.Millisecond
		want := strconv.FormatInt(b.MaxOfferAgeMs, 10)
		age, known := a.OldestQuoteAge(now)
		if !known {
			return &OfferShortfall{Code: CodeOfferStale, Field: field, Want: want,
				Message: "the age of the opportunity's quotes is not known, and the request requires at most " + most.String()}
		}
		if age > most {
			return &OfferShortfall{Code: CodeOfferStale, Field: field, Want: want,
				Have:    strconv.FormatInt(age.Milliseconds(), 10),
				Message: fmt.Sprintf("the older quote of the opportunity is %s old, more than %s %s", age.Round(time.Millisecond), field, want)}
		}
	}
	edge, name, field := b.MinNetAPR, "net APR after fees", "min_net_apr"
	if a.Type == ArbitrageTypeSpread {
		edge, name, field = b.MinNetSpread, "net spread", "min_net_spread"
	}
	if edge != nil {
		have, ok := a.NetEdge()
		if !ok || have.LessThan(*edge) {
			return &OfferShortfall{Code: CodeEdgeBelowMinimum, Field: field, Have: have.String(), Want: edge.String(),
				Message: fmt.Sprintf("the %s is %s%%, below %s %s", name, have, field, edge)}
		}
	}
	if least := b.MinTopUSD; least != nil {
		const field = "min_top_usd"
		top := a.EntryTopUSD()
		if !top.Valid {
			return &OfferShortfall{Code: CodeTopBelowMinimum, Field: field, Want: least.String(),
				Message: "what can be traded at the quoted prices is not known, and the request requires " + least.String() + " USD"}
		}
		if top.Decimal.LessThan(*least) {
			return &OfferShortfall{Code: CodeTopBelowMinimum, Field: field, Have: top.Decimal.String(), Want: least.String(),
				Message: fmt.Sprintf("%s USD can be traded at the quoted prices, below %s %s", top.Decimal, field, least)}
		}
	}
	return nil
}
