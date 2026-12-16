package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

const dealsUsage = `Usage:
  gembo deals show ID   one deal and its events; ID is the deal's or its position's
`

const dealShowDescription = `Show one deal: the offer that was accepted, as the API read it when it created
the position, what was shown when that was another version, and the deal's
events in the order they happened, with who did each. ID is a deal ID or a
position ID; a deal outlives a deleted position. It reads what is stored and asks
no venue. -json prints everything, payloads and offers in full.
`

// maxDealDetail is how much of an event's payload the table shows; -json has all.
const maxDealDetail = 120

func (a *app) deals(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("deals needs a subcommand\n\n%s", dealsUsage)
	}
	if args[0] != "show" {
		return usagef("unknown deals subcommand %q\n\n%s", args[0], dealsUsage)
	}
	fs := a.flags("deals show", "gembo deals show ID|POSITION_ID", dealShowDescription)
	rest, err := a.parse(fs, args[1:])
	if err != nil {
		return err
	}
	id, err := oneID("deals show", rest)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/deals/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var d DealDetail
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("read deal: %w", err)
	}
	var out bytes.Buffer
	renderDeal(&out, d)
	a.write(out.Bytes())
	return nil
}

// offerLine says what an offer held: its version and net edge, or why there is
// none.
func offerLine(o Offer) string {
	if o.Schema == 0 {
		if o.Absent != "" {
			return "none (" + clean(string(o.Absent)) + ")"
		}
		return "from before offers were typed"
	}
	if o.Arbitrage == nil {
		return "none (" + clean(string(o.Absent)) + ")"
	}
	edge := ""
	switch {
	case o.Arbitrage.Funding != nil:
		edge = ", net APR after fees " + pct(o.Arbitrage.Funding.Fees.NetAPRAfterFees)
	case o.Arbitrage.Spread != nil:
		edge = ", net spread " + pct(o.Arbitrage.Spread.NetSpreadPct)
	}
	read := ""
	if !o.ReadAt.IsZero() {
		read = ", read " + ts(o.ReadAt)
	}
	return "version " + clean(o.Version) + edge + read
}

// actorName says who did something, and with what.
func actorName(actor Actor) string {
	name := string(actor.Kind)
	switch {
	case actor.Client != "":
		name += " (" + actor.Client + ")"
	case actor.Path != "":
		name += " (" + actor.Path + ")"
	}
	return clean(name)
}

func renderDeal(out *bytes.Buffer, d DealDetail) {
	deal := d.Deal
	fmt.Fprintf(out, "Deal %s (%s, %s)\n", clean(deal.ID), clean(string(deal.State)), clean(deal.Origin))
	position := clean(deal.PositionID)
	if position == "" {
		position = "deleted"
	}
	fmt.Fprintf(out, "  position    %s\n", position)
	fmt.Fprintf(out, "  opportunity %s\n", clean(deal.OpportunityKey))
	fmt.Fprintf(out, "  offer       %s\n", offerLine(deal.OfferAtCreate))
	if deal.OfferShown != nil {
		fmt.Fprintf(out, "  shown       %s\n", offerLine(*deal.OfferShown))
	}
	fmt.Fprintf(out, "  created     %s by %s\n", ts(deal.CreatedAt), actorName(deal.CreatedBy))
	if deal.EndedAt != nil {
		reason := ""
		if deal.EndReason != "" {
			reason = " (" + clean(deal.EndReason) + ")"
		}
		fmt.Fprintf(out, "  ended       %s%s\n", ts(*deal.EndedAt), reason)
	}
	if len(d.Events) == 0 {
		fmt.Fprintln(out, "Events: none")
		return
	}
	fmt.Fprintln(out, "Events:")
	tw := newTable(out)
	tw.row("  AT\tEVENT\tBY\tDETAIL")
	for _, e := range d.Events {
		kind := clean(string(e.Kind))
		if e.Derived {
			kind += " (derived)"
		}
		detail := clean(string(e.Payload))
		if detail == "{}" {
			detail = ""
		}
		if r := []rune(detail); len(r) > maxDealDetail {
			detail = string(r[:maxDealDetail-3]) + "..."
		}
		tw.row("  %s\t%s\t%s\t%s", ts(e.At), kind, actorName(e.Actor), detail)
	}
	tw.flush()
}
