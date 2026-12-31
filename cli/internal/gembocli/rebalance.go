package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/shopspring/decimal"
)

const rebalanceUsage = `Usage:
  gembo rebalance [-coin C]            how far each venue has drifted, and the moves that would fix it
  gembo rebalance set -coin C -target VENUE=PCT... [-buffer N] [-buffer-pct P] [-drift-pct P] [-drift-amount N]
  gembo rebalance clear -coin C        forget a coin's targets
Gembo suggests moves and makes none.
`

// rebalanceRequest is the body of PUT /v1/rebalance/settings/{coin}.
type rebalanceRequest struct {
	Targets      map[string]string `json:"targets"`
	BufferAmount string            `json:"buffer_amount,omitempty"`
	BufferPct    string            `json:"buffer_pct,omitempty"`
	DriftPct     string            `json:"drift_pct,omitempty"`
	DriftAmount  string            `json:"drift_amount,omitempty"`
}

func (a *app) rebalance(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "set":
			return a.rebalanceSet(ctx, args[1:])
		case "clear":
			return a.rebalanceClear(ctx, args[1:])
		}
	}
	var coin string
	fs := a.flags("rebalance", "gembo rebalance [-coin C]", "For each coin with targets, show what every targeted venue holds, needs and\nshould hold, and the moves that would close the gaps, each with its network and\nfee. Nothing is suggested from a balance or a need that is not known, and the\ncommand then exits 1.\n\n"+rebalanceUsage)
	fs.StringVar(&coin, "coin", "", "one coin (default every one with targets)")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("unknown rebalance subcommand %q\n\n%s", rest[0], rebalanceUsage)
	}
	var q url.Values
	if coin != "" {
		q = url.Values{"coin": {coin}}
	}
	raw, err := a.call(ctx, http.MethodGet, rebalancePath, q, nil)
	if err != nil {
		return err
	}
	var reports []RebalanceReport
	if err := json.Unmarshal(raw, &reports); err != nil {
		return fmt.Errorf("read the rebalance: %w", err)
	}
	if a.asJSON {
		if err := a.emit(raw); err != nil {
			return err
		}
	} else if len(reports) == 0 {
		a.printf("no targets are set on %s (%s)\n", a.target, a.command("rebalance set"))
	} else {
		var out bytes.Buffer
		for i, r := range reports {
			if i > 0 {
				fmt.Fprintln(&out)
			}
			a.renderRebalance(&out, r)
		}
		a.write(out.Bytes())
	}
	if slices.ContainsFunc(reports, func(r RebalanceReport) bool { return !r.Report.Complete }) {
		a.eprintf("gembo: not everything is known, so nothing is suggested for some coins\n")
		return errReported
	}
	return nil
}

func (a *app) renderRebalance(out *bytes.Buffer, r RebalanceReport) {
	s := r.Settings
	fmt.Fprintf(out, "%s: total %s. A venue has drifted past %s%% of the total and %s. Buffer over margin: %s or %s%%.\n",
		clean(r.Report.Coin), figureOr(r.Report.Total, "unknown"), s.DriftPct, s.DriftAmount, s.BufferAmount, s.BufferPct)
	tw := newTable(out)
	tw.row("  VENUE\tSHARE\tHOLDS\tFREE\tNEEDS\tSHOULD HOLD\tOVER(+)/UNDER(-)\tON THE WAY\tSTATE")
	for _, v := range r.Report.Venues {
		state := "ok"
		switch {
		case v.Short:
			state = "SHORT of what it needs"
		case v.Drifted:
			state = "drifted"
		case !v.Gap.Valid:
			state = "-"
		}
		gap := "-"
		if v.Gap.Valid {
			gap = signed(v.Gap.Decimal)
		}
		tw.row("  %s\t%s%%\t%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(v.ExchangeID), v.TargetPct, figureOr(v.Held, "unknown"),
			figureOr(v.Free, "unknown"), figureOr(v.Need, "unknown"), figureOr(v.Target, "-"), gap, v.InTransit, state)
	}
	tw.flush()
	for _, p := range r.Report.Problems {
		fmt.Fprintf(out, "  Not known: %s\n", clean(p))
	}
	for _, w := range r.Report.Warnings {
		fmt.Fprintf(out, "  Note: %s\n", clean(w))
	}
	if !r.Report.Complete {
		return
	}
	if len(r.Moves) == 0 {
		fmt.Fprintln(out, "  Nothing to move.")
		return
	}
	fmt.Fprintln(out, "  Suggested moves:")
	for _, m := range r.Moves {
		fmt.Fprintf(out, "    %s %s from %s to %s", m.Amount, clean(r.Report.Coin), clean(m.From.Name), clean(m.To.Name))
		if !m.Possible {
			fmt.Fprintf(out, ": cannot be planned: %s\n", cleanList(m.Blockers))
			continue
		}
		if m.NetworkName != "" {
			fmt.Fprintf(out, " over %s", clean(m.NetworkName))
		}
		fmt.Fprintf(out, ", fee %s\n      %s\n", figureOr(m.Fee, "not stated"), a.command(fmt.Sprintf(
			"transfers plan -from %s -to %s -coin %s -amount %s", clean(m.From.AccountID), clean(m.To.AccountID), clean(r.Report.Coin), m.Amount)))
	}
}

// targetFlags collects -target VENUE=PCT, given once for each venue.
type targetFlags map[string]string

func (t targetFlags) String() string { return "" }

func (t targetFlags) Set(s string) error {
	venue, pct, ok := strings.Cut(s, "=")
	venue, pct = strings.ToLower(strings.TrimSpace(venue)), strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(pct), "%"))
	if d, err := decimal.NewFromString(pct); !ok || venue == "" || err != nil || !d.IsPositive() {
		return fmt.Errorf("say VENUE=PERCENT, like binance=50")
	}
	if _, twice := t[venue]; twice {
		return fmt.Errorf("%s is named twice", venue)
	}
	t[venue] = pct
	return nil
}

func (a *app) rebalanceSet(ctx context.Context, args []string) error {
	var coin string
	req := rebalanceRequest{Targets: map[string]string{}}
	fs := a.flags("rebalance set", "gembo rebalance set -coin C -target VENUE=PCT... [-buffer N] [-buffer-pct P] [-drift-pct P] [-drift-amount N]",
		"Say what share of a coin each venue should hold, adding up to 100. A venue you\ndo not name is left out. What a venue needs for its positions, with the buffer\n(the larger of -buffer and -buffer-pct of the margin), is kept whatever its\nshare. A venue has drifted when its gap is over -drift-pct of the total (default\n10) and over -drift-amount (default 100 for USDT and USDC, none for others).\nIt replaces the coin's settings.\n\n"+rebalanceUsage)
	fs.StringVar(&coin, "coin", "", "the coin, like USDT")
	fs.Var(targetFlags(req.Targets), "target", "a venue's share, like binance=50; once for each venue")
	fs.StringVar(&req.BufferAmount, "buffer", "", "an amount each venue holds over its margin")
	fs.StringVar(&req.BufferPct, "buffer-pct", "", "or a percentage of the margin, whichever is more")
	fs.StringVar(&req.DriftPct, "drift-pct", "", "the drift that matters, in percent of the total")
	fs.StringVar(&req.DriftAmount, "drift-amount", "", "and at least this much")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 || coin == "" || len(req.Targets) == 0 {
		return usagef("rebalance set needs -coin and at least one -target\n\n%s", rebalanceUsage)
	}
	raw, err := a.call(ctx, http.MethodPut, rebalancePath+"/settings/"+url.PathEscape(coin), nil, req)
	if err != nil {
		return fmt.Errorf("set the targets: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var s RebalanceSettings
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("read the settings: %w", err)
	}
	var venues []string
	for v := range s.Targets {
		venues = append(venues, v)
	}
	slices.Sort(venues)
	shares := make([]string, len(venues))
	for i, v := range venues {
		shares[i] = clean(v) + " " + s.Targets[v].String() + "%"
	}
	a.printf("Targets of %s on %s: %s. Drift: %s%% and %s. Buffer: %s or %s%%.\n", clean(s.Coin), a.target,
		strings.Join(shares, ", "), s.DriftPct, s.DriftAmount, s.BufferAmount, s.BufferPct)
	return nil
}

func (a *app) rebalanceClear(ctx context.Context, args []string) error {
	var coin string
	fs := a.flags("rebalance clear", "gembo rebalance clear -coin C", "Forget a coin's targets and buffer.\n")
	fs.StringVar(&coin, "coin", "", "the coin, like USDT")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 || coin == "" {
		return usagef("rebalance clear needs -coin")
	}
	raw, err := a.call(ctx, http.MethodDelete, rebalancePath+"/settings/"+url.PathEscape(coin), nil, nil)
	if err != nil {
		return fmt.Errorf("forget the targets: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	a.printf("The targets of %s are forgotten on %s\n", clean(strings.ToUpper(coin)), a.target)
	return nil
}
