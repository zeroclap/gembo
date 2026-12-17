package gembocli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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
	rows, at, err := a.readRows(ctx, pair.kind, pair.symbol)
	if err != nil {
		return out, err
	}
	out.at = at
	for _, row := range rows {
		if row.arb.Symbol != pair.symbol {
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

// readOpportunityList reads the API's opportunities of one strategy and its time
// of the reading: those of one symbol, spelled as the API spells it, or every
// one when symbol is empty. The whole list is the largest reply there is, so it
// has a bound of its own (issue #203); a command that wants one pair names its
// symbol, and gets a few rows whatever the markets grow to.
func (a *app) readOpportunityList(ctx context.Context, kind, symbol string) (json.RawMessage, time.Time, error) {
	var query url.Values
	if symbol != "" {
		query = url.Values{"symbol": {symbol}}
	}
	return a.callAtMost(ctx, maxListBytes, http.MethodGet, "/v1/arbitrage/"+kind, query, nil)
}

// readRows reads the opportunities of one strategy, those of one symbol when
// symbol is not empty, and the API's time of the reading. A row without the body
// of its kind says nothing about a trade, and is left out.
func (a *app) readRows(ctx context.Context, kind, symbol string) ([]opportunityRow, time.Time, error) {
	raw, at, err := a.readOpportunityList(ctx, kind, symbol)
	if err != nil {
		return nil, at, err
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(raw, &raws); err != nil {
		return nil, at, fmt.Errorf("read %s opportunities: %w", kind, err)
	}
	var rows []opportunityRow
	for _, rr := range raws {
		row := opportunityRow{raw: rr}
		if err := json.Unmarshal(rr, &row.arb); err != nil {
			return nil, at, fmt.Errorf("read %s opportunities: %w", kind, err)
		}
		if (kind == kindFunding && row.arb.Funding == nil) || (kind == kindSpread && row.arb.Spread == nil) {
			continue
		}
		rows = append(rows, row)
	}
	return rows, at, nil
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
