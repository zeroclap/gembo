package gembocli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// pairRef names a trade: a strategy on one symbol, the exchange to go long on
// (for a spread, the one to buy on) and the one to go short on.
type pairRef struct {
	kind, symbol, long, short string
}

func (p pairRef) legs() string {
	if p.kind == kindSpread {
		return fmt.Sprintf("buy (long) %s, sell (short) %s", clean(p.long), clean(p.short))
	}
	return fmt.Sprintf("long %s, short %s", clean(p.long), clean(p.short))
}

func (p pairRef) String() string { return clean(p.symbol) + ", " + p.legs() }

// pairOpportunity is what the API has for a pair now.
type pairOpportunity struct {
	pair pairRef
	// row is the opportunity of this trade, nil when there is none.
	row *opportunityRow
	// reversed is that there is one the other way round.
	reversed bool
	// at is the API's time of the reading.
	at time.Time
}

// readPairOpportunity reads the opportunities of the pair's strategy and finds
// the one for this trade. The API has at most one for two exchanges, in the
// direction that pays, so the direction is part of what is looked for.
func (a *app) readPairOpportunity(ctx context.Context, pair pairRef) (pairOpportunity, error) {
	out := pairOpportunity{pair: pair}
	raw, at, err := a.callAt(ctx, http.MethodGet, "/v1/arbitrage/"+pair.kind, nil, nil)
	if err != nil {
		return out, err
	}
	out.at = at
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return out, fmt.Errorf("read %s opportunities: %w", pair.kind, err)
	}
	for _, rr := range rows {
		row := opportunityRow{raw: rr}
		if err := json.Unmarshal(rr, &row.arb); err != nil {
			return out, fmt.Errorf("read %s opportunities: %w", pair.kind, err)
		}
		// A row without the body of its kind says nothing about the trade.
		if row.arb.Symbol != pair.symbol ||
			(pair.kind == kindFunding && row.arb.Funding == nil) || (pair.kind == kindSpread && row.arb.Spread == nil) {
			continue
		}
		switch long, short := row.legs(); {
		case long == pair.long && short == pair.short:
			out.row = &row
		case long == pair.short && short == pair.long:
			out.reversed = true
		}
	}
	return out, nil
}

// missing says that there is no opportunity for the trade.
func (o pairOpportunity) missing() string {
	s := fmt.Sprintf("there is no %s opportunity for %s", o.pair.kind, o.pair)
	if o.reversed {
		other := o.pair
		other.long, other.short = other.short, other.long
		s += " (there is one the other way round: " + other.legs() + ")"
	}
	return s
}
