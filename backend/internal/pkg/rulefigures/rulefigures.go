// Package rulefigures reads and works out the figures that entry and exit rules
// compare (issue #362): position-manager acts on them and the API shows them, so
// that the two cannot differ.
//
// A figure that cannot be told is Unknown, with why, and never satisfies a
// condition. A quote or funding rate that the quality policy refuses is not
// read.
package rulefigures

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// Reader reads what rules are judged on.
type Reader interface {
	GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error)
	GetFundingRate(ctx context.Context, exchangeID, symbol string) (*domain.FundingRate, error)
	GetMarket(ctx context.Context, exchangeID, symbol string) (*domain.Market, error)
}

// Leg is what was read of one leg of a pair.
type Leg struct {
	Venue string
	// Ticker is nil when it cannot be decided on, and QuoteWhy says why.
	Ticker   *domain.Ticker
	QuoteWhy string
	// Funding is nil when there is no rate that can be used, and FundingWhy says
	// why.
	Funding    *domain.FundingRate
	FundingWhy string
	Market     *domain.Market
}

// Pair is both legs, as read for one judgement.
type Pair struct{ Long, Short Leg }

// Read reads each leg's ticker, funding rate and market, as they can be used at
// now.
func Read(ctx context.Context, r Reader, quality domain.QualityPolicy, now time.Time,
	symbol, longID, shortID string) Pair {
	read := func(venue string) Leg {
		l := Leg{Venue: venue}
		if r == nil {
			l.QuoteWhy, l.FundingWhy = "no_market_data", "no_market_data"
			return l
		}
		switch ticker, err := r.GetTicker(ctx, venue, symbol); {
		case err != nil:
			l.QuoteWhy = "quote_unread"
		case ticker == nil:
			l.QuoteWhy = "no_quote"
		case ticker.CheckUsable(now, quality) != nil:
			l.QuoteWhy = "quote_unusable"
		default:
			l.Ticker = ticker
		}
		switch rate, err := r.GetFundingRate(ctx, venue, symbol); {
		case err != nil:
			l.FundingWhy = "funding_unread"
		case rate == nil:
			l.FundingWhy = "no_funding_rate"
		case rate.IsStale(now, quality):
			l.FundingWhy = "funding_stale"
		case rate.IntervalHours <= 0:
			l.FundingWhy = "funding_interval_unknown"
		default:
			l.Funding = rate
		}
		if m, err := r.GetMarket(ctx, venue, symbol); err == nil {
			l.Market = m
		}
		return l
	}
	return Pair{Long: read(longID), Short: read(shortID)}
}

// Prices are the best prices a chunk of a phase would trade at: the long leg's
// and the short leg's. Going in the long leg buys at its ask and the short leg
// sells at its bid; coming out, the other way round. why says that there are
// none.
func (p Pair) Prices(phase domain.WorkPhase) (long, short decimal.Decimal, why string) {
	for _, l := range []Leg{p.Long, p.Short} {
		if l.Ticker == nil {
			return decimal.Zero, decimal.Zero, l.QuoteWhy
		}
	}
	if phase == domain.WorkExit {
		return p.Long.Ticker.Bid, p.Short.Ticker.Ask, ""
	}
	return p.Long.Ticker.Ask, p.Short.Ticker.Bid, ""
}

// Spread is the spread of a phase at these prices.
func Spread(phase domain.WorkPhase, long, short decimal.Decimal) decimal.NullDecimal {
	if phase == domain.WorkExit {
		return domain.ExitSpreadOf(long, short)
	}
	return domain.SpreadInOf(long, short)
}

// FundingAPR is what the direction held earns, per 8 hours and a year, and why
// not when it cannot be told.
func (p Pair) FundingAPR() (per8h, apr decimal.Decimal, why string) {
	for _, l := range []Leg{p.Long, p.Short} {
		if l.Funding == nil {
			return decimal.Zero, decimal.Zero, l.FundingWhy
		}
	}
	per8h, ok := domain.Funding8hPct(*p.Long.Funding, *p.Short.Funding)
	if !ok {
		return decimal.Zero, decimal.Zero, "funding_interval_unknown"
	}
	return per8h, domain.FundingAPRPct(per8h), ""
}

// Figures are what rules compare in a phase, with the spread at these prices;
// why says that there are none.
func (p Pair) Figures(phase domain.WorkPhase, long, short decimal.Decimal, why string) domain.Figures {
	f := domain.Figures{}
	switch spread := Spread(phase, long, short); {
	case why != "":
		f[domain.FigureSpread] = domain.Unknown(why)
	case !spread.Valid:
		f[domain.FigureSpread] = domain.Unknown("no_price")
	default:
		f[domain.FigureSpread] = domain.Known(spread.Decimal)
	}

	per8h, apr, fundingWhy := p.FundingAPR()
	if fundingWhy != "" {
		for _, figure := range []domain.Figure{domain.FigureFundingAPR, domain.FigureFunding8h, domain.FigureNetAPR} {
			f[figure] = domain.Unknown(fundingWhy)
		}
		return f
	}
	f[domain.FigureFundingAPR], f[domain.FigureFunding8h] = domain.Known(apr), domain.Known(per8h)
	f[domain.FigureNetAPR] = domain.Unknown("fees_unknown")
	if p.Long.Market != nil && p.Short.Market != nil {
		if fees, ok := domain.RoundTripFeesPct(*p.Long.Market, *p.Short.Market); ok {
			f[domain.FigureNetAPR] = domain.Known(apr.Sub(fees))
		}
	}
	return f
}

// AtBest are the figures of a phase with the spread at the best prices.
func (p Pair) AtBest(phase domain.WorkPhase) domain.Figures {
	long, short, why := p.Prices(phase)
	return p.Figures(phase, long, short, why)
}
