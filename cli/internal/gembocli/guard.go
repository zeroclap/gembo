package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	// Halt is what users are told of the platform's halt, nil while trading is
	// on, and PausedAt when the user signed in paused their own trading.
	Halt     *HaltNotice `json:"halt"`
	PausedAt *time.Time  `json:"trading_paused_at"`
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
	MarginTopUp           guardTopUpCaps  `json:"margin_topup"`
}

// guardTopUpCaps are the caps of automatic margin top-ups, which refuse nothing
// else (issue #377).
type guardTopUpCaps struct {
	MaxTransfer   decimal.Decimal `json:"max_transfer_usd"`
	MaxLegDay     decimal.Decimal `json:"max_leg_day_usd"`
	MaxAccountDay decimal.Decimal `json:"max_account_day_usd"`
	Reserve       decimal.Decimal `json:"reserve_usd"`
}

// set reports whether all four are set: with one missing no top-up is made.
func (c guardTopUpCaps) set() bool {
	return c.MaxTransfer.IsPositive() && c.MaxLegDay.IsPositive() && c.MaxAccountDay.IsPositive() &&
		c.Reserve.IsPositive()
}

func (c guardTopUpCaps) String() string {
	if !c.set() {
		return "NOT SET: no margin is added by itself"
	}
	return fmt.Sprintf("%s a transfer, %s a leg a day, %s an account a day, %s left free",
		c.MaxTransfer, c.MaxLegDay, c.MaxAccountDay, c.Reserve)
}

type killSwitch struct {
	Halted bool      `json:"halted"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

// guardTotals is what GET /v1/order-guard of the admin API serves: what is in
// use of the caps, counted over all users (issue #398).
type guardTotals struct {
	Settings   *guardSettings `json:"settings"`
	SettingsAt *time.Time     `json:"settings_at"`
	Usage      *guardUsage    `json:"usage"`
}

type guardUsage struct {
	OpenPositions      int                        `json:"open_positions"`
	VenueGrossNotional map[string]decimal.Decimal `json:"venue_gross_notional_usd"`
	RealizedPnLToday   decimal.Decimal            `json:"realized_pnl_today_usd"`
	Unpriced           []string                   `json:"unpriced"`
}

// halted says that the platform is halted, with what users are told of it, and
// "" while it is not.
func (g guardState) halted() string {
	if !g.KillSwitch.Halted {
		return ""
	}
	return "the platform is halted " + g.haltSince()
}

// haltSince is since when the halt holds and what users are told of it. The
// message comes last, being another's words. An API that serves no notice of the
// halt still says since when and why on the kill switch.
func (g guardState) haltSince() string {
	since, message, detail := g.KillSwitch.Since, g.KillSwitch.Reason, ""
	if h := g.Halt; h != nil {
		since, message, detail = h.Since, h.Message, " ("+clean(string(h.Kind))
		if h.ExpectedBack != nil {
			detail += ", expected back " + ts(*h.ExpectedBack)
		}
		detail += ")"
	}
	return fmt.Sprintf("since %s%s: %s", ts(since), detail, orDash(message))
}

// paused says that the user paused their own trading, and "" when they have not.
func (g guardState) paused() string {
	if g.PausedAt == nil {
		return ""
	}
	return "you paused your own trading at " + ts(*g.PausedAt)
}

// stopped says which of the two keeps what opens or adds from being sent, the
// platform's halt or the user's own pause: both when both do, and "" when
// neither does.
func (g guardState) stopped() string {
	halted, paused := g.halted(), g.paused()
	if halted != "" && paused != "" {
		return paused + ", and " + halted
	}
	return halted + paused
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
	// Staff's, which is gembo-admin's.
	if len(args) > 0 && args[0] == "totals" {
		return movedToAdmin("guard totals")(a, ctx, args[1:])
	}
	var w watchFlags
	fs := a.flags("guard", "gembo guard [-watch] [-interval 2s]", "Show whether position-manager takes requests now, then the order guard: its mode\nand caps, whether the platform is halted and whether you paused your own trading.\nThe mode and caps are what position-manager enforces, as it published them when it\nstarted. What is in use of the caps is counted over all users, and is staff's\n(gembo-admin guard totals).\n"+watchDescription)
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
	renderMode(out, g.Settings, g.SettingsAt)
	if s := g.Settings; s != nil {
		paths := make([]string, 0, len(s.Automatic))
		for _, name := range slices.Sorted(maps.Keys(s.Automatic)) {
			paths = append(paths, fmt.Sprintf("%s %s", clean(name), onOff(s.Automatic[name])))
		}
		fmt.Fprintf(out, "  automatic     %s\n", orDash(strings.Join(paths, ", ")))
	}
	if g.KillSwitch.Halted {
		fmt.Fprintf(out, "  platform      HALTED %s\n", g.haltSince())
		fmt.Fprintln(out, "                nothing that opens or increases exposure is sent; closes are not held back")
	} else {
		fmt.Fprintln(out, "  platform      not halted")
	}
	if g.PausedAt != nil {
		fmt.Fprintf(out, "  your trading  PAUSED since %s (gembo trading resume ends it)\n", ts(*g.PausedAt))
		fmt.Fprintln(out, "                nothing that opens or adds to your positions is sent; closes are not held back")
	} else {
		fmt.Fprintln(out, "  your trading  not paused")
	}
	if len(g.MissingCaps) > 0 {
		fmt.Fprintf(out, "  missing caps  %s: while any is unset, nothing that opens or increases exposure is approved\n",
			clean(strings.Join(g.MissingCaps, ", ")))
	}

	var c guardCaps
	if g.Settings != nil {
		c = g.Settings.Caps
	}
	fmt.Fprintln(out, "  caps (USDT)")
	tw := newTable(out)
	tw.row("    CAP\tLIMIT")
	tw.row("    max_order_notional_usd\t%s", capValue(c.MaxOrderNotional.IsPositive(), c.MaxOrderNotional))
	tw.row("    max_leg_notional_usd\t%s", capValue(c.MaxLegNotional.IsPositive(), c.MaxLegNotional))
	tw.row("    max_venue_gross_notional_usd\t%s", capValue(c.MaxVenueGrossNotional.IsPositive(), c.MaxVenueGrossNotional))
	tw.row("    max_open_positions\t%s", capValue(c.MaxOpenPositions > 0, c.MaxOpenPositions))
	tw.row("    max_leverage\t%s", capValue(c.MaxLeverage > 0, c.MaxLeverage))
	tw.row("    max_daily_realized_loss_usd\t%s", capValue(c.MaxDailyRealizedLoss.IsPositive(), c.MaxDailyRealizedLoss))
	tw.flush()
	if g.Settings == nil {
		fmt.Fprintln(out, "  (limits are unknown until position-manager has published its settings)")
	} else {
		fmt.Fprintf(out, "  top-up caps   %s\n", c.MarginTopUp)
	}
}

// renderMode prints the mode position-manager enforces, or that it is not known.
func renderMode(out *bytes.Buffer, s *guardSettings, at *time.Time) {
	if s == nil {
		fmt.Fprintln(out, "  mode          unknown: position-manager has not published its settings, so it is not running or has never started")
		return
	}
	note := ""
	switch s.Mode {
	case "off":
		note = " (nothing is sent)"
	case "dry_run":
		note = " (nothing is sent; what would be is recorded)"
	}
	fmt.Fprintf(out, "  mode          %s%s; env %s; published %s\n", clean(s.Mode), note, clean(s.Env), tsPtr(at))
}

// capValue is a cap as it is printed: one that is not set says so.
func capValue(set bool, v any) string {
	if !set {
		return "NOT SET"
	}
	return fmt.Sprint(v)
}

const guardTotalsDescription = `For staff: what is in use of the order guard's caps, counted over all users: the
open positions, the notional on each venue and today's realized loss. No user is
shown these.
`

var errNoTotals = errors.New(`this API serves no totals over all users: that is the admin API's (name it with -api, or "gembo-admin api use NAME")`)

func (a *app) readTotals(ctx context.Context) (guardTotals, json.RawMessage, error) {
	var t guardTotals
	raw, err := a.call(ctx, http.MethodGet, "/v1/order-guard", nil, nil)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return t, nil, fmt.Errorf("%w: %w", errNoTotals, err)
		}
		return t, nil, err
	}
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, nil, fmt.Errorf("read the order guard's totals: %w", err)
	}
	// The trading API has a route of the same name, with no totals in it.
	if t.Usage == nil {
		return t, nil, errNoTotals
	}
	return t, raw, nil
}

// adminGuard is gembo-admin's "guard", which has the totals alone: the mode, the
// caps and a user's own pause are what gembo's "guard" shows.
func (a *app) adminGuard(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "totals" {
		return usagef("guard has one subcommand here: gembo-admin guard totals")
	}
	return a.guardTotals(ctx, args[1:])
}

func (a *app) guardTotals(ctx context.Context, args []string) error {
	var w watchFlags
	fs := a.flags("guard totals", "gembo-admin guard totals [-watch] [-interval 2s]", guardTotalsDescription+watchDescription)
	w.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("guard totals takes no arguments, not %q", rest[0])
	}
	if err := w.check(fs); err != nil {
		return err
	}
	return a.printOrWatch(ctx, w, func(ctx context.Context) (reading, error) {
		t, raw, err := a.readTotals(ctx)
		if err != nil {
			return reading{}, err
		}
		var out bytes.Buffer
		t.render(&out)
		return reading{text: out.Bytes(), data: raw}, nil
	})
}

func (t guardTotals) render(out *bytes.Buffer) {
	fmt.Fprintln(out, "Order guard, over all users")
	renderMode(out, t.Settings, t.SettingsAt)
	u := *t.Usage
	venues := make([]string, 0, len(u.VenueGrossNotional))
	for _, v := range slices.Sorted(maps.Keys(u.VenueGrossNotional)) {
		venues = append(venues, fmt.Sprintf("%s %s", clean(v), u.VenueGrossNotional[v]))
	}
	var c guardCaps
	if t.Settings != nil {
		c = t.Settings.Caps
	}
	fmt.Fprintln(out, "  caps (USDT)")
	tw := newTable(out)
	tw.row("    CAP\tLIMIT\tIN USE")
	tw.row("    max_venue_gross_notional_usd\t%s\t%s", capValue(c.MaxVenueGrossNotional.IsPositive(), c.MaxVenueGrossNotional), orDash(strings.Join(venues, ", ")))
	tw.row("    max_open_positions\t%s\t%d", capValue(c.MaxOpenPositions > 0, c.MaxOpenPositions), u.OpenPositions)
	tw.row("    max_daily_realized_loss_usd\t%s\trealized P&L today %s", capValue(c.MaxDailyRealizedLoss.IsPositive(), c.MaxDailyRealizedLoss), u.RealizedPnLToday)
	tw.flush()
	if t.Settings == nil {
		fmt.Fprintln(out, "  (limits are unknown until position-manager has published its settings)")
	}
	if len(u.Unpriced) > 0 {
		fmt.Fprintf(out, "  unpriced      %s: exposure with no usable price is not in the venue totals\n", clean(strings.Join(u.Unpriced, ", ")))
	}
	fmt.Fprintln(out, "  note          realized P&L is the price P&L of the reduce-only fills Gembo sent this UTC day; fees and funding are not in it")
}

// Results of one position in flatten.
const (
	flattenRequested     = "close_requested"
	flattenAlreadyClosed = "already_closing"
	flattenStaleClosing  = "stale_closing"
	flattenNotClosable   = "not_closable"
	flattenFailed        = "failed"
	// Of a deal that had not entered: it was cancelled, or could not be.
	flattenCancelled    = "cancelled"
	flattenNotCancelled = "not_cancelled"
	// With -wait, in place of close_requested and already_closing.
	flattenClosed    = "closed"
	flattenNotClosed = "not_closed"
)

// flattenResult is one position, or one waiting deal (DealID, with the state it
// was in).
type flattenResult struct {
	PositionID string         `json:"position_id,omitempty"`
	DealID     string         `json:"deal_id,omitempty"`
	Symbol     string         `json:"symbol"`
	Status     PositionStatus `json:"status"` // before the request
	Result     string         `json:"result"`
	ClosingFor *int64         `json:"closing_for_seconds,omitempty"` // of one already closing
	Error      string         `json:"error,omitempty"`
}

func (a *app) flatten(ctx context.Context, args []string) error {
	var yes bool
	var staleAfter, wait time.Duration
	fs := a.flags("flatten", "gembo flatten [-yes] [-stale-after 5m] [-wait 5m]", "Cancel every deal that is still waiting to enter, naming it, then ask\nposition-manager to close every open position, with reduce-only orders. A\nposition that is still pending or opening cannot be closed yet and is reported,\nand so is one that has been closing for longer than -stale-after. When the order\nguard's mode sends nothing, it says so and exits 1. With -wait it then waits for\nthe closes, and exits 1 for any that is not done in that time.\nflatten does not pause: run trading pause first to stop new opens.\n")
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

	// Deals that are waiting to enter are cancelled before the positions are
	// listed, so that none enters while the positions are being closed. A
	// failure to read them does not keep a position from being closed.
	waiting, dealsErr := a.waitingDeals(ctx)
	if dealsErr != nil {
		a.eprintf("gembo: waiting deals could not be listed: %v\n", dealsErr)
	}
	active, now, err := a.activePositions(ctx)
	if err != nil {
		return err
	}
	if len(active) == 0 && len(waiting) == 0 {
		if a.asJSON {
			if dealsErr != nil {
				return a.emit([]flattenResult{{Result: flattenFailed, Error: "waiting deals could not be listed: " + dealsErr.Error()}})
			}
			return a.emit([]flattenResult{})
		}
		a.println("No open positions, no waiting deals: nothing to flatten.")
		if dealsErr != nil {
			return errReported
		}
		return nil
	}

	closable, closing := closeCounts(active)
	if !a.asJSON {
		var out bytes.Buffer
		if len(waiting) > 0 {
			fmt.Fprintln(&out, "Waiting to enter:")
			tw := newTable(&out)
			tw.row("DEAL\tSTATE\tSYMBOL\tLONG\tSHORT")
			for _, d := range waiting {
				tw.row("%s\t%s\t%s\t%s\t%s", clean(d.ID), clean(string(d.State)), clean(d.Symbol), clean(d.LongExchangeID), clean(d.ShortExchangeID))
			}
			tw.flush()
		}
		if len(active) > 0 {
			tw := newTable(&out)
			tw.row("ID\tSTATUS\tSYMBOL\tLONG\tSHORT")
			for _, p := range active {
				tw.row("%s\t%s\t%s\t%s\t%s", clean(p.ID), p.Status, clean(p.Symbol), clean(p.LongExchangeID), clean(p.ShortExchangeID))
			}
			tw.flush()
		}
		a.write(out.Bytes())
	}
	// Said before the question, so that the answer is given knowing it.
	held := ""
	if closable+closing > 0 {
		if held = a.closeHeldBack(ctx); held != "" {
			a.eprintf("gembo: %s: no position will be closed\n", held)
		}
	}
	if (closable > 0 || len(waiting) > 0) && !yes {
		var asks []string
		if len(waiting) > 0 {
			asks = append(asks, fmt.Sprintf("cancel %d waiting deal(s)", len(waiting)))
		}
		if closable > 0 {
			asks = append(asks, fmt.Sprintf("ask position-manager to close %d position(s)", closable))
		}
		question := strings.Join(asks, " and ")
		question = strings.ToUpper(question[:1]) + question[1:]
		if err := a.confirm(fmt.Sprintf("%s on %s?", question, a.target)); err != nil {
			return err
		}
	}

	results := make([]flattenResult, 0, len(waiting)+len(active))
	if dealsErr != nil {
		results = append(results, flattenResult{Result: flattenFailed, Error: "waiting deals could not be listed: " + dealsErr.Error()})
	}
	for _, d := range waiting {
		r := flattenResult{DealID: d.ID, Symbol: d.Symbol, Status: PositionStatus(d.State), Result: flattenCancelled}
		if err := a.cancelDeal(ctx, d.ID); err != nil {
			r.Result, r.Error = flattenNotCancelled, err.Error()
		}
		results = append(results, r)
	}
	if len(waiting) > 0 {
		// One may have entered before it was cancelled: it is a position now.
		if active, now, err = a.activePositions(ctx); err != nil {
			return err
		}
		if _, closing := closeCounts(active); held == "" && closing+len(active) > 0 {
			held = a.closeHeldBack(ctx)
		}
	}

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
			subject := r.PositionID
			if r.DealID != "" {
				subject = "deal " + r.DealID
			}
			line := strings.TrimSpace(fmt.Sprintf("%s %s", clean(subject), clean(r.Symbol))) + ": " + strings.ReplaceAll(r.Result, "_", " ")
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
		what := "position(s)"
		if len(waiting) > 0 {
			what = "waiting deal(s) and position(s)"
		}
		a.printf("%d %s: %d needing attention.%s\n", len(results), what, problems, next)
		if stuck > 0 {
			a.println("A closing position takes no second close. " + stuckAdvice)
		}
	}
	if problems > 0 {
		return errReported
	}
	return nil
}

// waitingDeals is the signed-in user's deals that have not entered.
func (a *app) waitingDeals(ctx context.Context) ([]DealSummary, error) {
	raw, err := a.call(ctx, http.MethodGet, "/v1/deals", url.Values{"state": {string(dealProposed) + "," + string(dealArmed)}}, nil)
	if err != nil {
		return nil, err
	}
	var deals []DealSummary
	if err := json.Unmarshal(raw, &deals); err != nil {
		return nil, fmt.Errorf("read deals: %w", err)
	}
	return deals, nil
}

func (a *app) cancelDeal(ctx context.Context, id string) error {
	_, err := a.call(ctx, http.MethodPost, "/v1/deals/"+url.PathEscape(id)+"/cancel", nil, nil)
	return err
}

// activePositions is the positions that are not finished, and the API's time.
func (a *app) activePositions(ctx context.Context) ([]Position, time.Time, error) {
	names := make([]string, len(activeStatuses))
	for i, s := range activeStatuses {
		names[i] = string(s)
	}
	raw, now, err := a.callAt(ctx, http.MethodGet, "/v1/positions", url.Values{"status": {strings.Join(names, ",")}}, nil)
	if err != nil {
		return nil, now, fmt.Errorf("list positions: %w", err)
	}
	var positions []Position
	if err := json.Unmarshal(raw, &positions); err != nil {
		return nil, now, fmt.Errorf("read positions: %w", err)
	}
	return positions, now, nil
}

// closeCounts is how many of the positions can be asked to close, and how many
// already are closing.
func closeCounts(positions []Position) (closable, closing int) {
	for _, p := range positions {
		switch p.Status {
		case PositionStatusOpen, PositionStatusPartiallyOpen:
			closable++
		case PositionStatusClosing:
			closing++
		}
	}
	return closable, closing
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
