package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/shopspring/decimal"
)

const positionFundingDescription = `List the funding payments Gembo has recorded for one position, each as the
venue reported it: when, which leg and exchange, the rate that applied, and the
amount (positive is received, negative is paid), then the sums per leg and in
total. Amounts are in the position's settle currency.

pnl show has only the sum. This lists each payment, to compare with the funding
history in the venue's own screen. It reads what is stored and asks no venue; a
payment shows once position-manager has collected it, which is some time after
the venue paid it.
`

func (a *app) positionFunding(ctx context.Context, args []string) error {
	fs := a.flags("positions funding", "gembo positions funding ID", positionFundingDescription)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID("positions funding", rest)
	if err != nil {
		return err
	}
	// The funding route answers an empty list for an ID that is no position of
	// the user's, which would read as "none paid yet": the position is asked for
	// first, so that a wrong ID is an error.
	posRaw, err := a.call(ctx, http.MethodGet, positionPath(id, ""), nil, nil)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, positionPath(id, "/funding"), nil, nil)
	if err != nil {
		return fmt.Errorf("list funding payments: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var p Position
	if err := json.Unmarshal(posRaw, &p); err != nil {
		return fmt.Errorf("read position: %w", err)
	}
	var payments []FundingPayment
	if err := json.Unmarshal(raw, &payments); err != nil {
		return fmt.Errorf("read funding payments: %w", err)
	}
	var out bytes.Buffer
	renderFundingPayments(&out, p, payments)
	a.write(out.Bytes())
	return nil
}

func renderFundingPayments(out *bytes.Buffer, p Position, payments []FundingPayment) {
	fmt.Fprintf(out, "Funding payments of position %s: %s, %s, long %s, short %s\n",
		clean(p.ID), clean(p.Symbol), clean(string(p.Status)), clean(p.LongExchangeID), clean(p.ShortExchangeID))
	if len(payments) == 0 {
		fmt.Fprintln(out, "none recorded yet (the venues pay at their funding times, and position-manager collects each payment some time after)")
		return
	}
	sorted := slices.Clone(payments)
	slices.SortStableFunc(sorted, func(x, y FundingPayment) int { return x.FundedAt.Compare(y.FundedAt) })
	tw := newTable(out)
	tw.row("FUNDED AT\tLEG\tEXCHANGE\tRATE\tPAYMENT")
	byLeg := map[string]decimal.Decimal{}
	var legs []string
	total := decimal.Zero
	for _, f := range sorted {
		tw.row("%s\t%s\t%s\t%s\t%s", ts(f.FundedAt), clean(f.Leg), clean(f.ExchangeID), fractionPct(f.Rate), signed(f.Payment))
		if _, seen := byLeg[f.Leg]; !seen {
			legs = append(legs, f.Leg)
		}
		byLeg[f.Leg] = byLeg[f.Leg].Add(f.Payment)
		total = total.Add(f.Payment)
	}
	tw.flush()
	for _, leg := range legs {
		fmt.Fprintf(out, "  %s leg  %s (%d payment(s))\n", clean(leg), signed(byLeg[leg]), countLeg(sorted, leg))
	}
	fmt.Fprintf(out, "  total     %s (positive is received; in the settle currency)\n", signed(total))
}

func countLeg(payments []FundingPayment, leg string) int {
	n := 0
	for _, f := range payments {
		if f.Leg == leg {
			n++
		}
	}
	return n
}
