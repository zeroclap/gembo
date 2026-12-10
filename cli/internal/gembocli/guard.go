package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// guardState is what GET /v1/order-guard serves, read here without the order
// guard's own package, which would bring the venue adapters into this binary.
type guardState struct {
	Settings    *guardSettings `json:"settings"`
	SettingsAt  *time.Time     `json:"settings_at"`
	MissingCaps []string       `json:"missing_caps"`
	KillSwitch  killSwitch     `json:"kill_switch"`
	Usage       guardUsage     `json:"usage"`
	// Listening is whether position-manager takes requests now; nil is unknown.
	Listening *bool `json:"position_manager_listening"`
}

type guardSettings struct {
	Env       string          `json:"env"`
	Mode      string          `json:"mode"`
	Automatic map[string]bool `json:"automatic"`
	Caps      guardCaps       `json:"caps"`
}

type guardCaps struct {
	MaxOrderNotional      decimal.Decimal `json:"max_order_notional_usd"`
	MaxLegNotional        decimal.Decimal `json:"max_leg_notional_usd"`
	MaxVenueGrossNotional decimal.Decimal `json:"max_venue_gross_notional_usd"`
	MaxOpenPositions      int             `json:"max_open_positions"`
	MaxLeverage           int             `json:"max_leverage"`
	MaxDailyRealizedLoss  decimal.Decimal `json:"max_daily_realized_loss_usd"`
}

type killSwitch struct {
	Halted bool      `json:"halted"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

type guardUsage struct {
	OpenPositions      int                        `json:"open_positions"`
	VenueGrossNotional map[string]decimal.Decimal `json:"venue_gross_notional_usd"`
	RealizedPnLToday   decimal.Decimal            `json:"realized_pnl_today_usd"`
	Unpriced           []string                   `json:"unpriced"`
}

// The guard's modes that matter here; any other sends nothing, like "off".
const (
	modeLive   = "live"
	modeDryRun = "dry_run"
)

// closeHeldBack says why a close asked for now would not reach a venue: only the
// guard's mode holds a close back. It returns "" when closes are sent, and also
// when that cannot be told, which it says on stderr: reading the guard never
// stands between an operator and a close.
func (a *app) closeHeldBack(ctx context.Context) string {
	return a.heldByMode(ctx, "a close")
}

// heldByMode is closeHeldBack for anything only the mode holds back, which what
// names.
func (a *app) heldByMode(ctx context.Context, what string) string {
	g, _, err := a.readGuard(ctx)
	switch {
	case err != nil:
		a.eprintf("gembo: warning: the order guard could not be read (%s), so whether %s is sent is unknown\n", clean(err.Error()), what)
	case g.Settings == nil:
		a.eprintf("gembo: warning: position-manager has not published its order guard settings, so whether %s is sent is unknown\n", what)
	case g.Settings.Mode != modeLive:
		return modeHolds(g.Settings.Mode)
	}
	return ""
}

// modeHolds says that a guard mode other than live sends nothing.
func modeHolds(mode string) string {
	return fmt.Sprintf("the order guard mode is %s, so nothing will be sent to a venue", clean(mode))
}

func (a *app) readGuard(ctx context.Context) (guardState, json.RawMessage, error) {
	var g guardState
	raw, err := a.call(ctx, http.MethodGet, "/v1/order-guard", nil, nil)
	if err != nil {
		return g, nil, err
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		return g, nil, fmt.Errorf("read order guard: %w", err)
	}
	return g, raw, nil
}

func (a *app) guard(ctx context.Context, args []string) error {
	var w watchFlags
	fs := a.flags("guard", "gembo guard [-watch] [-interval 2s]", "Show whether position-manager takes requests now, then the order guard: its mode,\nthe kill switch, the caps and how much of them is in use. The mode and caps are what\nposition-manager enforces, as it published them when it started.\n"+watchDescription)
	w.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("guard takes no arguments, not %q", rest[0])
	}
	if err := w.check(fs); err != nil {
		return err
	}
	return a.printOrWatch(ctx, w, func(ctx context.Context) (reading, error) {
		g, raw, err := a.readGuard(ctx)
		if err != nil {
			return reading{}, err
		}
		var out bytes.Buffer
		g.render(&out)
		return reading{text: out.Bytes(), data: raw}, nil
	})
}

func (g guardState) render(out *bytes.Buffer) {
	fmt.Fprintln(out, "Order guard")
	switch {
	case g.Listening == nil:
		fmt.Fprintln(out, "  manager       unknown: whether position-manager takes requests could not be told")
	case *g.Listening:
		fmt.Fprintln(out, "  manager       listening for requests")
	default:
		fmt.Fprintln(out, "  manager       NOT LISTENING: position-manager is stopped or still starting, so opens and closes are refused")
	}
	if g.Settings == nil {
		fmt.Fprintln(out, "  mode          unknown: position-manager has not published its settings, so it is not running or has never started")
	} else {
		s := g.Settings
		note := ""
		switch s.Mode {
		case "off":
			note = " (nothing is sent)"
		case "dry_run":
			note = " (nothing is sent; what would be is recorded)"
		}
		fmt.Fprintf(out, "  mode          %s%s; env %s; published %s\n", clean(s.Mode), note, clean(s.Env), tsPtr(g.SettingsAt))
		paths := make([]string, 0, len(s.Automatic))
		for _, name := range slices.Sorted(maps.Keys(s.Automatic)) {
			paths = append(paths, fmt.Sprintf("%s %s", clean(name), onOff(s.Automatic[name])))
		}
		fmt.Fprintf(out, "  automatic     %s\n", orDash(strings.Join(paths, ", ")))
	}
	if g.KillSwitch.Halted {
		fmt.Fprintf(out, "  kill switch   ON since %s: %s\n", ts(g.KillSwitch.Since), orDash(g.KillSwitch.Reason))
		fmt.Fprintln(out, "                nothing that opens or increases exposure is sent; closes are not held back")
	} else {
		fmt.Fprintln(out, "  kill switch   off")
	}
	if len(g.MissingCaps) > 0 {
		fmt.Fprintf(out, "  missing caps  %s: while any is unset, nothing that opens or increases exposure is approved\n",
			clean(strings.Join(g.MissingCaps, ", ")))
	}

	u := g.Usage
	venues := make([]string, 0, len(u.VenueGrossNotional))
	for _, v := range slices.Sorted(maps.Keys(u.VenueGrossNotional)) {
		venues = append(venues, fmt.Sprintf("%s %s", clean(v), u.VenueGrossNotional[v]))
	}
	limit := func(set bool, v any) string {
		if !set {
			return "NOT SET"
		}
		return fmt.Sprint(v)
	}
	var c guardCaps
	if g.Settings != nil {
		c = g.Settings.Caps
	}
	fmt.Fprintln(out, "  caps (USDT)")
	tw := newTable(out)
	tw.row("    CAP\tLIMIT\tIN USE")
	tw.row("    max_order_notional_usd\t%s\t-", limit(c.MaxOrderNotional.IsPositive(), c.MaxOrderNotional))
	tw.row("    max_leg_notional_usd\t%s\t-", limit(c.MaxLegNotional.IsPositive(), c.MaxLegNotional))
	tw.row("    max_venue_gross_notional_usd\t%s\t%s", limit(c.MaxVenueGrossNotional.IsPositive(), c.MaxVenueGrossNotional), orDash(strings.Join(venues, ", ")))
	tw.row("    max_open_positions\t%s\t%d", limit(c.MaxOpenPositions > 0, c.MaxOpenPositions), u.OpenPositions)
	tw.row("    max_leverage\t%s\t-", limit(c.MaxLeverage > 0, c.MaxLeverage))
	tw.row("    max_daily_realized_loss_usd\t%s\trealized P&L today %s", limit(c.MaxDailyRealizedLoss.IsPositive(), c.MaxDailyRealizedLoss), u.RealizedPnLToday)
	tw.flush()
	if g.Settings == nil {
		fmt.Fprintln(out, "  (limits are unknown until position-manager has published its settings)")
	}
	if len(u.Unpriced) > 0 {
		fmt.Fprintf(out, "  unpriced      %s: exposure with no usable price is not in the venue totals\n", clean(strings.Join(u.Unpriced, ", ")))
	}
	fmt.Fprintln(out, "  note          realized P&L is the price P&L of the reduce-only fills Gembo sent this UTC day; fees and funding are not in it")
}

func (a *app) halt(ctx context.Context, args []string) error {
	var reason string
	fs := a.flags("halt", "gembo halt [-reason TEXT]", "Set the kill switch. Nothing that opens or increases exposure is sent until resume;\nclosing is never held back.\n")
	fs.StringVar(&reason, "reason", "", "why, kept with the halt and shown by guard")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("halt takes flags only, not %q", rest[0])
	}
	raw, err := a.call(ctx, http.MethodPost, "/v1/order-guard/halt", nil, map[string]string{"reason": reason})
	if err != nil {
		return err
	}
	return a.printKillSwitch(raw)
}

func (a *app) resume(ctx context.Context, args []string) error {
	fs := a.flags("resume", "gembo resume", "Clear the kill switch. Not every user may: halting is open to all, resuming takes\nthe right to (create-user -can-resume). Whether anything is then sent still depends\non the mode, the caps and the switch of each automatic path: see guard.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("resume takes no arguments, not %q", rest[0])
	}
	raw, err := a.call(ctx, http.MethodPost, "/v1/order-guard/resume", nil, nil)
	if err != nil {
		return err
	}
	return a.printKillSwitch(raw)
}

func (a *app) printKillSwitch(raw json.RawMessage) error {
	if a.asJSON {
		return a.emit(raw)
	}
	var ks killSwitch
	if err := json.Unmarshal(raw, &ks); err != nil {
		return fmt.Errorf("read kill switch: %w", err)
	}
	if ks.Halted {
		a.printf("Kill switch ON for %s since %s: %s\nNothing that opens or increases exposure will be sent; closes are not held back. Clear it with: %s\n",
			a.target, ts(ks.Since), orDash(ks.Reason), a.command("resume"))
		return nil
	}
	a.printf("Kill switch off for %s. Run %s to see the mode and caps that now apply.\n", a.target, a.command("guard"))
	return nil
}

// Results of one position in flatten.
const (
	flattenRequested     = "close_requested"
	flattenAlreadyClosed = "already_closing"
	flattenStaleClosing  = "stale_closing"
	flattenNotClosable   = "not_closable"
	flattenFailed        = "failed"
	// With -wait, in place of close_requested and already_closing.
	flattenClosed    = "closed"
	flattenNotClosed = "not_closed"
)

type flattenResult struct {
	PositionID string         `json:"position_id"`
	Symbol     string         `json:"symbol"`
	Status     PositionStatus `json:"status"` // before the request
	Result     string         `json:"result"`
	ClosingFor *int64         `json:"closing_for_seconds,omitempty"` // of one already closing
	Error      string         `json:"error,omitempty"`
}

func (a *app) flatten(ctx context.Context, args []string) error {
	var yes bool
	var staleAfter, wait time.Duration
	fs := a.flags("flatten", "gembo flatten [-yes] [-stale-after 5m] [-wait 5m]", "Ask position-manager to close every open position, with reduce-only orders. A\nposition that is still pending or opening cannot be closed yet and is reported,\nand so is one that has been closing for longer than -stale-after. When the order\nguard's mode sends nothing, it says so and exits 1. With -wait it then waits for\nthe closes, and exits 1 for any that is not done in that time.\nflatten does not halt: run halt first to stop new opens.\n")
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	fs.DurationVar(&staleAfter, "stale-after", staleAfterDefault, "how long a position may be closing before it is reported as stuck")
	fs.DurationVar(&wait, "wait", 0, "then wait up to this long, like 5m, for the closes to finish; 0 does not wait")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("flatten takes flags only, not %q", rest[0])
	}
	// 0 would read as "no limit" to some and "at once" to others.
	if staleAfter <= 0 {
		return usagef("-stale-after must be more than 0, not %s", staleAfter)
	}
	if wait < 0 {
		return usagef("-wait must not be negative, not %s", wait)
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}

	names := make([]string, len(activeStatuses))
	for i, s := range activeStatuses {
		names[i] = string(s)
	}
	raw, now, err := a.callAt(ctx, http.MethodGet, "/v1/positions", url.Values{"status": {strings.Join(names, ",")}}, nil)
	if err != nil {
		return fmt.Errorf("list positions: %w", err)
	}
	var active []Position
	if err := json.Unmarshal(raw, &active); err != nil {
		return fmt.Errorf("read positions: %w", err)
	}
	if len(active) == 0 {
		if a.asJSON {
			return a.emit([]flattenResult{})
		}
		a.println("No open positions: nothing to flatten.")
		return nil
	}

	closable, closing := 0, 0
	for _, p := range active {
		switch p.Status {
		case PositionStatusOpen, PositionStatusPartiallyOpen:
			closable++
		case PositionStatusClosing:
			closing++
		}
	}
	if !a.asJSON {
		var out bytes.Buffer
		tw := newTable(&out)
		tw.row("ID\tSTATUS\tSYMBOL\tLONG\tSHORT")
		for _, p := range active {
			tw.row("%s\t%s\t%s\t%s\t%s", clean(p.ID), p.Status, clean(p.Symbol), clean(p.LongExchangeID), clean(p.ShortExchangeID))
		}
		tw.flush()
		a.write(out.Bytes())
	}
	// Said before the question, so that the answer is given knowing it.
	held := ""
	if closable+closing > 0 {
		if held = a.closeHeldBack(ctx); held != "" {
			a.eprintf("gembo: %s: no position will be closed\n", held)
		}
	}
	if closable > 0 && !yes {
		if err := a.confirm(fmt.Sprintf("Ask position-manager to close %d position(s) on %s?", closable, a.target)); err != nil {
			return err
		}
	}

	results := make([]flattenResult, 0, len(active))
	for _, p := range active {
		r := flattenResult{PositionID: p.ID, Symbol: p.Symbol, Status: p.Status}
		switch p.Status {
		case PositionStatusOpen, PositionStatusPartiallyOpen:
			if _, err := a.requestClose(ctx, p.ID); err != nil {
				r.Result, r.Error = flattenFailed, err.Error()
			} else {
				r.Result, r.Error = flattenRequested, held
			}
		case PositionStatusClosing:
			age := closingFor(p, now)
			r.Result, r.ClosingFor, r.Error = flattenAlreadyClosed, age.seconds(), held
			if age.stale(staleAfter) {
				r.Result, r.Error = flattenStaleClosing, age.describe(staleAfter)
			}
		default:
			r.Result = flattenNotClosable
			r.Error = fmt.Sprintf("a %s position cannot be closed yet", p.Status)
		}
		results = append(results, r)
	}
	// A close that the mode holds back is not waited for: it will not happen.
	waits := wait > 0 && held == ""
	stillClosing := 0
	if waits {
		if stillClosing, err = a.awaitCloses(ctx, wait, results); err != nil {
			return err
		}
	}

	problems, stuck := 0, stillClosing
	for _, r := range results {
		// Every result with an error needs someone, a close that will not be
		// sent included.
		if r.Error != "" {
			problems++
		}
		if r.Result == flattenStaleClosing {
			stuck++
		}
	}
	if a.asJSON {
		if err := a.emit(results); err != nil {
			return err
		}
	} else {
		for _, r := range results {
			line := fmt.Sprintf("%s %s: %s", clean(r.PositionID), clean(r.Symbol), strings.ReplaceAll(r.Result, "_", " "))
			if r.Result == flattenAlreadyClosed && r.ClosingFor != nil {
				line += fmt.Sprintf(" for %s", time.Duration(*r.ClosingFor)*time.Second)
			}
			if r.Error != "" {
				line += " (" + clean(r.Error) + ")"
			}
			a.println(line)
		}
		next := " A requested close is done when the position is closed: " + a.command("positions list -status open,partially_open,closing")
		if waits {
			next = ""
		}
		a.printf("%d position(s): %d needing attention.%s\n", len(results), problems, next)
		if stuck > 0 {
			a.println("A closing position takes no second close. " + stuckAdvice)
		}
	}
	if problems > 0 {
		return errReported
	}
	return nil
}

// awaitCloses waits for the closes that are under way and writes on each result
// how it ended. It returns how many positions are still closing.
func (a *app) awaitCloses(ctx context.Context, timeout time.Duration, results []flattenResult) (int, error) {
	var positions []*waited
	var at []int
	for i, r := range results {
		if r.Result == flattenRequested || r.Result == flattenAlreadyClosed {
			positions = append(positions, &waited{id: r.PositionID, closeAsked: true})
			at = append(at, i)
		}
	}
	if len(positions) == 0 {
		return 0, nil
	}
	a.eprintf("Waiting up to %s for %d close(s)...\n", timeout, len(positions))
	if err := a.await(ctx, untilStatus(PositionStatusClosed), timeout, positions); err != nil {
		return 0, err
	}
	stillClosing := 0
	for i, w := range positions {
		r := &results[at[i]]
		r.ClosingFor = nil
		if w.reached {
			r.Result, r.Error = flattenClosed, ""
			continue
		}
		r.Result, r.Error = flattenNotClosed, w.reason()
		if w.p.Status == PositionStatusClosing {
			stillClosing++
		}
	}
	return stillClosing, nil
}
