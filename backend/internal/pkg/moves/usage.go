package moves

import (
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
)

func decimalOf(d decimal.Decimal) decimal.NullDecimal { return decimal.NewNullDecimal(d) }

// Usage is what already counts against a user's caps of a coin, the move exclude
// left out: of the UTC day, what was reserved today and has moved or may have; of
// what is under way, every move with a step whose arrival is not in.
func Usage(all []domain.Transfer, coin, destination, exclude string, now time.Time) transferguard.Usage {
	day := now.UTC().Truncate(24 * time.Hour)
	var u transferguard.Usage
	for _, t := range all {
		if t.Send == nil || t.Coin != coin || t.ID == exclude {
			continue
		}
		if InFlight(t) {
			u.InTransit = u.InTransit.Add(t.Amount)
		}
		if at := t.Send.ReservedAt; at != nil && !at.Before(day) && Moved(t) {
			u.Day = u.Day.Add(t.Amount)
			if t.To.AccountID == destination {
				u.DestinationDay = u.DestinationDay.Add(t.Amount)
			}
		}
	}
	return u
}

// SourceBusy says whether another step is on its way out of the account.
func SourceBusy(all []domain.Transfer, accountID string) bool {
	return slices.ContainsFunc(all, func(t domain.Transfer) bool {
		return t.Send != nil && slices.ContainsFunc(t.Send.Steps, func(s domain.SendStep) bool {
			return s.State.InFlight() && s.FromAccountID == accountID
		})
	})
}
