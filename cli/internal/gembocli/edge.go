package gembocli

// The edge being bought (issue #136): what positions open shows before it asks,
// and holds against -min-net-apr or -min-net-spread.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// decimalFlag reads a flag that is nil unless it was given. An empty value, from
// an unset variable say, is refused and not taken as "no minimum".
func decimalFlag(into **decimal.Decimal) func(string) error {
	return func(value string) error {
		d, err := decimal.NewFromString(strings.TrimSpace(value))
		if err != nil {
			return errors.New("not a number")
		}
		*into = &d
		return nil
	}
}

// ageFlag reads a flag that is nil unless it was given: a positive duration in
// whole milliseconds, which is what the API counts.
func ageFlag(into **time.Duration) func(string) error {
	return func(value string) error {
		d, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil || d <= 0 || d%time.Millisecond != 0 {
			return errors.New("not a positive duration in whole milliseconds, like 5s")
		}
		*into = &d
		return nil
	}
}

// kind is the strategy of the position being opened: the API makes it a spread
// position when it has a target or a stop-loss.
func (o *openFlags) kind() string {
	if o.target != "" || o.stopLoss != "" {
		return kindSpread
	}
	return kindFunding
}

// minimum is the least edge the operator accepts, nil when none was given, and
// the flag that gives it.
func (o *openFlags) minimum() (*decimal.Decimal, string) {
	if o.kind() == kindSpread {
		return o.minNetSpread, "-min-net-spread"
	}
	return o.minNetAPR, "-min-net-apr"
}

// edge is the opportunity of the position being opened, as one reading found it.
type edge struct {
	pairOpportunity
	err error // why it could not be read
}

func (a *app) readEdge(ctx context.Context, o openFlags) edge {
	opp, err := a.readPairOpportunity(ctx, pairRef{kind: o.kind(), symbol: o.symbol, long: o.long, short: o.short})
	return edge{pairOpportunity: opp, err: err}
}

// raw is the opportunity as the API wrote it, nil when there is none.
func (e edge) raw() json.RawMessage {
	if e.row == nil {
		return nil
	}
	return e.row.raw
}

// offer is what was shown of the opportunity, to send with the create; nil when
// there was none to show, or the API gave it no identity.
func (e edge) offer() *createOffer {
	if e.row == nil || e.row.arb.Key == "" || e.row.arb.Version == "" {
		return nil
	}
	return &createOffer{Key: e.row.arb.Key, Version: e.row.arb.Version, Shown: e.row.raw}
}

// nothingCreated says so of a refusal the API gives for the offer, which stores
// nothing.
func nothingCreated(err error) error {
	var ae *APIError
	if errors.As(err, &ae) {
		switch ae.Code {
		case CodeOfferGone, CodeOfferUnavailable, CodeOfferStale, CodeEdgeBelowMinimum:
			return fmt.Errorf("nothing was created: %w", err)
		}
	}
	return err
}

// render writes the edge for the confirmation. compared is that a minimum was
// given.
func (e edge) render(out *bytes.Buffer, compared bool) {
	notCompared := ""
	if !compared {
		notCompared = ", so nothing is compared"
	}
	switch {
	case e.err != nil:
		fmt.Fprintf(out, "  edge      the %s opportunities could not be read (%s)%s\n", e.pair.kind, clean(e.err.Error()), notCompared)
		return
	case e.row == nil:
		fmt.Fprintf(out, "  edge      %s%s\n", e.missing(), notCompared)
		return
	}
	if f := e.row.arb.Funding; e.pair.kind == kindFunding {
		fmt.Fprintf(out, "  edge      net APR after fees %s (APR %s, net rate %s per 8h, open spread %s, exit spread %s, book round trip %s)\n",
			pct(f.Fees.NetAPRAfterFees), pct(f.APR), fractionPct(f.NetRate8h), pct(f.OpenSpread), nullPct(f.ExitSpread), nullPct(f.BookRoundTripPct))
		fmt.Fprintf(out, "  payment   next %s\n", nextPaymentText(f.NextPayment, e.at))
	} else {
		s := e.row.arb.Spread
		fmt.Fprintf(out, "  edge      net spread %s (spread %s less round-trip fees %s)\n",
			pct(s.NetSpreadPct), pct(s.SpreadPct), pct(s.Fees.RoundTripFeesPct))
		fmt.Fprintf(out, "  exit      spread %s now (target and stop-loss are in this unit), book round trip %s\n",
			nullPct(s.ExitSpreadPct), nullPct(s.BookRoundTripPct))
	}
	age, known := e.row.oldestQuoteAge(e.at)
	fmt.Fprintf(out, "  quotes    the older is %s old; computed %s ago\n", ageText(age, known), e.row.computedText(e.at))
}

// below is why the position must not be created: its edge is under the minimum
// asked for, or there is none to hold against it. It is nil when no minimum was
// given.
func (e edge) below(o openFlags) error {
	least, flagName := o.minimum()
	if least == nil {
		return nil
	}
	switch {
	case e.err != nil:
		return fmt.Errorf("%s cannot be checked, so nothing was created: %w", flagName, e.err)
	case e.row == nil:
		return fmt.Errorf("%s cannot be met, because %s: nothing was created", flagName, e.missing())
	}
	name, value := e.value()
	if value.LessThan(*least) {
		// In full: rounded, it could read as the minimum it is below.
		return fmt.Errorf("the %s is %s%%, below %s %s: nothing was created", name, value, flagName, least)
	}
	return nil
}

// value is the edge of an opportunity that was found, and its name.
func (e edge) value() (string, decimal.Decimal) {
	if e.pair.kind == kindFunding {
		return "net APR after fees", e.row.arb.Funding.Fees.NetAPRAfterFees
	}
	return "net spread", e.row.arb.Spread.NetSpreadPct
}

// meets is nil when there is an opportunity whose edge is at least least, else
// why not.
func (e edge) meets(least decimal.Decimal) error {
	switch {
	case e.err != nil:
		return fmt.Errorf("the opportunity cannot be read: %w", e.err)
	case e.row == nil:
		return errors.New(e.missing())
	}
	if name, value := e.value(); value.LessThan(least) {
		return fmt.Errorf("the %s is %s%%, below the minimum", name, value)
	}
	return nil
}
