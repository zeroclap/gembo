package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
)

const fundingRatesDescription = `Show an exchange's funding rates as market-data-collector last fetched them. With
a SYMBOL, like BTC/USDT:USDT, show that one in full.

  rate           what a long pays a short at each funding time, in percent of the
                 position; a negative one is paid by the short to the long
  interval       the time between fundings; ? when the venue does not say
  mark, index    the venue's mark and index price; - where it gives none

The age is the time since the rate was fetched, by the API's clock. The API calls
it STALE when it is too old to build an opportunity on (150s unless it is
configured otherwise).
` + watchDescription

func (a *app) fundingRates(ctx context.Context, args []string) error {
	var l listFlags
	var w watchFlags
	fs := a.flags("funding-rates", "gembo funding-rates [-symbol TEXT] [-limit N] [-watch] EXCHANGE [SYMBOL]", fundingRatesDescription)
	l.register(fs)
	w.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := l.check(fs); err != nil {
		return err
	}
	if err := w.check(fs); err != nil {
		return err
	}
	exchange, symbol, err := marketArgs("funding-rates", rest, l)
	if err != nil {
		return err
	}
	if exchange == "" {
		return usagef("funding-rates needs an exchange: \"gembo exchanges\" lists them")
	}
	return a.printOrWatch(ctx, w, func(ctx context.Context) (reading, error) {
		if symbol == "" {
			return a.readFundingRates(ctx, exchange, l)
		}
		return a.readFundingRate(ctx, exchange, symbol)
	})
}

// fundingAge is how long ago a rate was fetched, as the API worked it out.
func fundingAge(f FundingRateView) string {
	if f.FetchedAt.IsZero() && f.UpdatedAt.IsZero() {
		return "?"
	}
	return spanText(max(0, time.Duration(f.AgeMs)*time.Millisecond))
}

func intervalText(hours int) string {
	if hours <= 0 {
		return "?"
	}
	return fmt.Sprintf("%dh", hours)
}

// optionalRate is a rate a venue may not give, which reads as zero.
func optionalRate(d decimal.Decimal) string {
	if d.IsZero() {
		return "-"
	}
	return fractionPct(d)
}

func (a *app) readFundingRates(ctx context.Context, exchange string, l listFlags) (reading, error) {
	raw, now, err := a.readExchange(ctx, "funding-rates", "funding rate", exchange, "")
	if err != nil {
		return reading{}, err
	}
	rows, err := narrow(raw, func(f FundingRateView) string { return f.Symbol }, l, a.asJSON)
	if err != nil {
		return reading{}, fmt.Errorf("read funding rates: %w", err)
	}
	return readingOf(rows, func(out *bytes.Buffer) {
		fmt.Fprintf(out, "Funding rates of %s on %s, as of %s\n", clean(exchange), a.target, ts(now))
		if rows.none(out, "funding rates") {
			return
		}
		tw := newTable(out)
		tw.row("SYMBOL\tRATE\tINTERVAL\tNEXT FUNDING\tMARK\tINDEX\tAGE\tSTATE")
		for _, r := range rows.shown {
			f := r.v
			state := "ok"
			if f.Stale {
				state = "STALE"
			}
			tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(f.Symbol), fractionPct(f.Rate), intervalText(f.IntervalHours),
				ts(f.NextFundingTime), dec(f.MarkPrice), dec(f.IndexPrice), fundingAge(f), state)
		}
		tw.flush()
		rows.foot(out)
	})
}

func (a *app) readFundingRate(ctx context.Context, exchange, symbol string) (reading, error) {
	raw, now, err := a.readExchange(ctx, "funding-rates", "funding rate", exchange, symbol)
	if err != nil {
		return reading{}, err
	}
	var f FundingRateView
	if err := json.Unmarshal(raw, &f); err != nil {
		return reading{}, fmt.Errorf("read funding rate: %w", err)
	}
	next := ts(f.NextFundingTime)
	if !f.NextFundingTime.IsZero() && !now.IsZero() {
		next += " (" + relTime(f.NextFundingTime, now) + ")"
	}
	fetched := fundingAge(f) + " ago"
	if f.Stale {
		fetched += ", STALE (no opportunity is built on it)"
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Funding rate %s on %s, from %s, as of %s\n", clean(f.Symbol), clean(f.ExchangeID), a.target, ts(now))
	fmt.Fprintf(&out, "  rate           %s, interval %s\n", fractionPct(f.Rate), intervalText(f.IntervalHours))
	fmt.Fprintf(&out, "  next funding   %s\n", next)
	fmt.Fprintf(&out, "  next rate      %s (the venue's prediction)\n", optionalRate(f.NextFundingRate))
	fmt.Fprintf(&out, "  previous rate  %s\n", optionalRate(f.PreviousFundingRate))
	fmt.Fprintf(&out, "  mark price     %s\n", dec(f.MarkPrice))
	fmt.Fprintf(&out, "  index price    %s\n", dec(f.IndexPrice))
	fmt.Fprintf(&out, "  fetched        %s\n", fetched)
	return reading{text: out.Bytes(), data: raw}, nil
}
