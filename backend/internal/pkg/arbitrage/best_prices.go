package arbitrage

import (
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/depth"
)

// TopQuote is one leg's best bid and ask, as an opportunity carries them.
type TopQuote struct {
	ExchangeID string
	Bid, Ask   decimal.Decimal
}

// BestPrices is what the two legs' books would say if each held the whole size
// at its best price (issue #393): a book of one level a side, made of the leg's
// quotes, walked as a real one is. A simulation made without order books takes
// it, so that it charges the two half bid-ask widths and the gap between the
// legs, and nothing of what a size takes beyond the best price. long buys and
// short sells going in; qty, in base units, must be positive.
//
// A leg without both prices has nothing to fill at: the depth is then nil, so
// that the costs that need it are unknown, and the issues name the leg.
func BestPrices(long, short TopQuote, qty decimal.Decimal) (*domain.PairDepth, []domain.DepthIssue, error) {
	issues := []domain.DepthIssue{}
	books := make([]depth.Book, 2)
	for i, leg := range []struct {
		quote TopQuote
		side  domain.PositionSide
	}{{long, domain.PositionSideLong}, {short, domain.PositionSideShort}} {
		if !leg.quote.Bid.IsPositive() || !leg.quote.Ask.IsPositive() {
			issues = append(issues, domain.DepthIssue{
				ExchangeID: leg.quote.ExchangeID, Side: leg.side, Reason: domain.DepthNoPrice,
				Message: "the opportunity has no best bid and ask to price the size at",
			})
			continue
		}
		books[i] = depth.Book{
			Bids:         []depth.Level{{Price: leg.quote.Bid, Amount: qty}},
			Asks:         []depth.Level{{Price: leg.quote.Ask, Amount: qty}},
			ContractSize: decimal.NewFromInt(1), // the amounts above are base units
		}
	}
	if len(issues) > 0 {
		return nil, issues, nil
	}

	w, err := depth.WalkPair(books[0], books[1], qty)
	if err != nil {
		return nil, nil, err
	}
	leg := func(exchangeID string, mid decimal.Decimal, in, out depth.Result) domain.LegDepth {
		fill := func(r depth.Result) domain.DepthFill {
			return domain.DepthFill{
				AvgPrice:      r.AvgPrice,
				WorstPrice:    r.WorstPrice,
				ImpactPct:     r.ImpactPct,
				BeyondBestPct: r.BeyondBestPct,
			}
		}
		return domain.LegDepth{ExchangeID: exchangeID, Mid: mid, In: fill(in), Out: fill(out)}
	}
	return &domain.PairDepth{
		Quantity:       qty,
		Long:           leg(long.ExchangeID, w.LongMid, w.LongIn, w.LongOut),
		Short:          leg(short.ExchangeID, w.ShortMid, w.ShortIn, w.ShortOut),
		EntrySpreadPct: w.EntrySpreadPct,
		ExitSpreadPct:  w.ExitSpreadPct,
	}, issues, nil
}
