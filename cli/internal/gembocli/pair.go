package gembocli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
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

// readRows reads the opportunities of one symbol of a strategy, spelled as the
// API spells it, and the API's time of the reading. A row without the body of its
// kind says nothing about a trade, and is left out. It is a few rows whatever the
// markets grow to; a command that needs every row of a strategy reads them a
// page at a time (eachOpportunity).
func (a *app) readRows(ctx context.Context, kind, symbol string) ([]opportunityRow, time.Time, error) {
	raw, at, err := a.callAt(ctx, http.MethodGet, "/v1/arbitrage/"+kind, url.Values{"symbol": {symbol}}, nil)
	if err != nil {
		return nil, at, err
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(raw, &raws); err != nil {
		return nil, at, fmt.Errorf("read %s opportunities: %w", kind, err)
	}
	var rows []opportunityRow
	for _, rr := range raws {
		row, ok, err := parseOpportunityRow(kind, rr)
		if err != nil {
			return nil, at, err
		}
		if ok {
			rows = append(rows, row)
		}
	}
	return rows, at, nil
}

// parseOpportunityRow reads a row as the API wrote it. ok is false for a row
// without the body of its kind, which has nothing to show.
func parseOpportunityRow(kind string, raw json.RawMessage) (row opportunityRow, ok bool, err error) {
	row = opportunityRow{raw: raw}
	if err := json.Unmarshal(raw, &row.arb); err != nil {
		return row, false, fmt.Errorf("read %s opportunities: %w", kind, err)
	}
	if (kind == kindFunding && row.arb.Funding == nil) || (kind == kindSpread && row.arb.Spread == nil) {
		return row, false, nil
	}
	return row, true, nil
}

const (
	// opportunityPageRows is how many rows a request for a page of opportunities
	// asks for: about 1 MB of reply at 2 KB a row, so that a page stays far under
	// maxResponseBytes whatever a row grows to. The API refuses more than 1000.
	opportunityPageRows = 500
	// maxOpportunityPages bounds a read by pages, so that an API that always
	// answers with another cursor cannot keep a command reading for ever. It is
	// 5 million rows, 1,500 times the live list of December 2026.
	maxOpportunityPages = 10_000
)

// eachOpportunity reads every opportunity of one strategy a page at a time
// (issue #231) and calls visit with each row as the API wrote it, in the order
// of the pairs, not ranked. The list holds a row for every pair of venues of
// every symbol, so it grows with the square of the venues and no longer fits in
// one reply some day; a command that wants one pair asks for its symbol
// instead (readRows). A row that is stored throughout the read is on one page, and
// so is visited once. The time returned is the API's of the last page, which is
// the one that every row's age is told against: a row read earlier is older by
// the time the read took, not younger.
func (a *app) eachOpportunity(ctx context.Context, kind string, visit func(raw json.RawMessage) error) (time.Time, error) {
	var at time.Time
	seen := map[string]bool{}
	after := ""
	for pages := 1; ; pages++ {
		if pages > maxOpportunityPages {
			return at, fmt.Errorf("read %s opportunities: more than %d pages: the API does not end the list", kind, maxOpportunityPages)
		}
		query := url.Values{"limit": {strconv.Itoa(opportunityPageRows)}}
		if after != "" {
			query.Set("after", after)
		}
		r, err := a.callReply(ctx, http.MethodGet, "/v1/arbitrage/"+kind, query, nil)
		if err != nil {
			return at, err
		}
		at = r.at
		var raws []json.RawMessage
		if err := json.Unmarshal(r.data, &raws); err != nil {
			return at, fmt.Errorf("read %s opportunities: %w", kind, err)
		}
		for _, raw := range raws {
			if err := visit(raw); err != nil {
				return at, err
			}
		}
		if r.next == "" {
			return at, nil
		}
		if seen[r.next] {
			return at, fmt.Errorf("read %s opportunities: the API sent the cursor %q twice and would go on for ever", kind, r.next)
		}
		seen[r.next] = true
		after = r.next
	}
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
