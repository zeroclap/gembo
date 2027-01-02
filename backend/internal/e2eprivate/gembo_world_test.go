package e2eprivate

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2epublic"
)

// fakeAdminURL is where the world's admin API is said to be, and fakeAdminBinary
// the command that asks it.
const (
	fakeAdminURL    = "http://127.0.0.1:2"
	fakeAdminBinary = "gembo-admin"
)

// gembo is the world's gembo and gembo-admin binaries: it takes the command
// lines GemboCLI runs and prints and exits as the real ones do, from what the
// world holds. That GemboCLI and the real binaries agree is checked against the
// API's real handlers, in internal/service/api
// (TestGemboCLIDriverOfTheE2E...).
func (w *world) gembo(ctx context.Context, binary string, _, args []string, _ string) (GemboResult, error) {
	if err := ctx.Err(); err != nil {
		return GemboResult{}, err
	}
	if len(args) < 4 || args[0] != "-api" || args[2] != "-json" {
		return gemboSays(2, nil, "gembo: want -api, -json and a command"), nil
	}
	name, rest := args[3], args[4:]
	// Halting and resuming are the admin API's, asked with gembo-admin, and
	// nothing else is.
	staff := name == "halt" || name == "resume"
	if (args[1] == fakeAdminURL) != staff || (binary == fakeAdminBinary) != staff {
		return gemboAPIError(&APIError{Status: 404, Code: "not_found"}), nil
	}
	if (name == "positions" || name == "pnl" || name == "deals" || name == "opportunities" || name == "rules") && len(rest) > 0 {
		name, rest = name+" "+rest[0], rest[1:]
	}
	w.commands = append(w.commands, name)
	if w.f.gemboFails == name {
		return gemboSays(1, nil, "gembo: it broke"), nil
	}
	res, err := w.gemboCommand(ctx, name, rest)
	switch name {
	case w.f.gemboExitsZero:
		res.Code = 0
	case w.f.gemboExitsOne:
		res.Code = 1
	}
	return res, err
}

func (w *world) gemboCommand(ctx context.Context, name string, args []string) (GemboResult, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	str := func(n string) *string { return fs.String(n, "", "") }
	symbol, long, short := str("symbol"), str("long"), str("short")
	size, sizeType := str("size"), str("size-type")
	target, stop := str("target-spread"), str("stop-loss-spread")
	maxImpact := str("max-impact")
	status, note, want := str("status"), str("note"), str("for")
	_, _ = str("from"), str("to")
	leverage := fs.Int("leverage", 0, "")
	maxHold := fs.Duration("max-hold", 0, "")
	timeout := fs.Duration("timeout", 0, "")
	yes := fs.Bool("yes", false, "")
	trigger, topUpTo, accept := str("trigger"), str("target"), fs.Bool("now", false, "")
	minNetAPR := str("min-net-apr")
	expiresIn := fs.Duration("expires-in", 0, "")
	var rules ruleFlagSet
	rules.register(fs)
	// A positional argument may stand among the flags, as gembo takes it.
	id := ""
	var words []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return gemboSays(2, nil, "gembo: "+err.Error()), nil
		}
		if fs.NArg() == 0 {
			break
		}
		id, rest = fs.Arg(0), fs.Args()[1:]
		words = append(words, id)
	}
	// order prints the work order a rules command answers with.
	order := func(w domain.WorkOrder, err error) (GemboResult, error) {
		if err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, w, ""), nil
	}

	request := func() OpenRequest {
		number := func(s string) decimal.Decimal {
			if s == "" {
				return decimal.Zero
			}
			return decimal.RequireFromString(s)
		}
		if *sizeType != string(domain.SizeTypeQuantity) {
			panic("the run sizes its orders in the base asset, not by " + *sizeType)
		}
		return OpenRequest{
			Symbol: *symbol, Long: *long, Short: *short, Quantity: number(*size), Leverage: *leverage,
			Target: number(*target), StopLoss: number(*stop), MaxHold: *maxHold, MaxImpact: number(*maxImpact),
		}
	}
	preflight := map[string]any{"can_open": true, "errors": []any{}}
	// preflightOf is the preflight of a request, and whether it refuses.
	preflightOf := func(req OpenRequest) (map[string]any, bool) {
		over := w.overLimit(req)
		if len(over) == 0 {
			return preflight, false
		}
		var errs []any
		for _, message := range over {
			errs = append(errs, map[string]any{"code": "depth_limit", "message": message})
		}
		return map[string]any{"can_open": false, "errors": errs}, true
	}

	switch name {
	case "markets", "tickers", "funding-rates":
		return gemboSays(0, w.marketData(name, id), ""), nil

	case "positions funding":
		if _, err := w.Position(ctx, id); err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, w.payments(id), ""), nil

	case "positions preflight":
		if pf, refused := preflightOf(request()); refused {
			return gemboSays(1, pf, ""), nil
		}
		return gemboSays(0, preflight, ""), nil

	case "positions open":
		if !*yes {
			return gemboSays(2, nil, "gembo: -json needs -yes"), nil
		}
		if w.halted && !w.f.gemboIgnoresKillSwitch {
			return gemboSays(1, map[string]any{"preflight": preflight, "position": nil},
				"gembo: order guard: this will not be opened: the platform is halted since 2026-12-26T00:00:00Z (incident): e2e"), nil
		}
		if pf, refused := preflightOf(request()); refused {
			return gemboSays(1, map[string]any{"preflight": pf, "position": nil},
				"gembo: the preflight refuses this open, so nothing was created"), nil
		}
		p, err := w.create(request())
		if err != nil {
			return gemboAPIError(err), nil
		}
		if w.f.gemboLosesOpenReply {
			w.tick() // position-manager has opened it by the time anyone looks
			return gemboSays(1, nil, "gembo: Post \"/v1/positions\": connection reset by peer"), nil
		}
		offered := domain.Arbitrage{OfferKey: "funding|" + p.Symbol, Version: offeredVersion(request())}
		return gemboSays(0, map[string]any{"preflight": preflight, "opportunity": offered, "position": p}, ""), nil

	case "opportunities funding":
		return gemboSays(0, w.opportunities(), ""), nil

	case "rules show":
		o := w.order(id)
		if o == nil {
			return gemboAPIError(&APIError{Status: 404, Code: "not_found"}), nil
		}
		return order(o.WorkOrder, nil)

	case "rules add", "rules change", "rules cancel":
		if !*yes {
			return gemboSays(2, nil, "gembo: -json needs -yes"), nil
		}
		switch name {
		case "rules add":
			return order(w.addRules(id, &rules, *stop, *maxHold))
		case "rules change":
			return order(w.changeRules(id, &rules, *stop, *maxHold))
		}
		return order(w.cancelRules(id, *rules.side))

	case "deals arm":
		if len(rules.enter) > 0 {
			if !*yes || *expiresIn <= 0 || *maxImpact == "" || *minNetAPR != "" {
				return gemboSays(2, nil, "gembo: deals arm needs -yes, -max-impact and -expires-in, and no -min-net-apr"), nil
			}
			req := request()
			req.StopLoss, req.MaxHold = decimal.Zero, 0
			d, o := w.armByRules(req, &rules, *stop, *maxHold, *expiresIn)
			return gemboSays(0, map[string]any{"preflight": preflight, "deal": struct {
				domain.Deal
				WorkOrder domain.WorkOrder `json:"work_order"`
			}{d, o}}, ""), nil
		}
		if !*yes || *minNetAPR == "" || *expiresIn <= 0 || *maxImpact == "" {
			return gemboSays(2, nil, "gembo: deals arm needs -yes, -min-net-apr, -max-impact and -expires-in"), nil
		}
		d := w.arm(ArmRequest{OpenRequest: request(), MinNetAPR: decimal.RequireFromString(*minNetAPR), ExpiresIn: *expiresIn})
		return gemboSays(0, map[string]any{"preflight": preflight, "opportunity": nil, "deal": d}, ""), nil

	case "deals cancel":
		if err := w.CancelDeal(ctx, id); err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, domain.Deal{ID: id, State: domain.DealStateCancelled}, ""), nil

	case "deals show":
		deal, ok := w.dealTrace(id)
		if !ok {
			return gemboAPIError(&APIError{Status: 404, Code: "not_found"}), nil
		}
		return gemboSays(0, deal, ""), nil

	case "positions list":
		out := []domain.Position{}
		for i := 1; i <= len(w.positions) && !w.f.gemboListsNothing; i++ {
			p := w.positions[fmt.Sprintf("pos-%d", i)]
			if *status == "" || slices.Contains(strings.Split(*status, ","), string(p.Status)) {
				out = append(out, *p)
			}
		}
		return gemboSays(0, out, ""), nil

	case "positions show":
		p, err := w.Position(ctx, id)
		if err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, map[string]any{"position": p, "orders": w.orders[id], "margin_transfers": w.transfers[id]}, ""), nil

	case "positions auto-margin":
		set := ""
		if len(words) > 1 {
			id, set = words[0], words[1]
		}
		if set == "on" && !*yes {
			return gemboSays(2, nil, "gembo: -json needs -yes"), nil
		}
		out, err := w.autoMargin(id, set, *trigger, *topUpTo, *accept)
		if err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, out, ""), nil

	case "positions margin-close":
		set := ""
		if len(words) > 1 {
			id, set = words[0], words[1]
		}
		if set == "on" && !*yes {
			return gemboSays(2, nil, "gembo: -json needs -yes"), nil
		}
		out, err := w.marginClose(id, set, *trigger, *accept)
		if err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, out, ""), nil

	case "positions close":
		if !w.f.gemboSaysClosed {
			if err := w.close(id); err != nil {
				return gemboAPIError(err), nil
			}
		}
		p, err := w.Position(ctx, id)
		if err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, p, ""), nil

	case "positions wait":
		return w.gemboWait(ctx, id, domain.PositionStatus(*want), *timeout)

	case "pnl show":
		pnl, err := w.pnl(id)
		if err != nil {
			return gemboAPIError(err), nil
		}
		if !pnl.Complete {
			return gemboSays(1, pnl, "gembo: the P&L is incomplete"), nil
		}
		return gemboSays(0, pnl, ""), nil

	case "pnl reconcile":
		rec := w.reconciliation(id)
		if rec.Status != domain.ReconcileMatches {
			return gemboSays(1, rec, "gembo: the position does not agree with the ledgers"), nil
		}
		return gemboSays(0, rec, ""), nil

	case "pnl equity":
		rec := w.equity()
		if slices.ContainsFunc(rec.Accounts, func(a domain.AccountReconciliation) bool { return a.Status != domain.ReconcileMatches }) {
			return gemboSays(1, rec, "gembo: an account does not agree with its ledger"), nil
		}
		return gemboSays(0, rec, ""), nil

	case "guard":
		caps := config.OrderCaps{MaxOrderNotional: w.capUSD, MaxLegNotional: w.capLeg, MarginTopUp: fakeTopUpCaps}
		if w.f.capOver {
			caps.MaxOrderNotional = decimal.NewFromInt(100)
		}
		return gemboSays(0, map[string]any{
			"settings": map[string]any{
				"env": "ci", "mode": w.mode, "caps": caps,
				"automatic": config.AutomaticPaths{AutoClose: !w.f.autoPathsOff, Rebalance: true, SpreadMonitor: true, Reconcile: true,
					ArmedEntry: !w.f.armedSwitchedOff, ExitOrder: !w.f.exitSwitchedOff,
					MarginTopUp: !w.f.topUpSwitchedOff, MarginClose: !w.f.closeSwitchedOff},
			},
			"kill_switch":                domain.KillSwitch{Halted: w.halted},
			"position_manager_listening": !w.f.listenNever,
		}, ""), nil

	case "halt":
		if !*yes {
			return gemboSays(2, nil, "gembo: -json needs -yes"), nil
		}
		if err := w.Halt(ctx, *note); err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, map[string]any{"halted": true, "started": true}, ""), nil

	case "resume":
		if !*yes {
			return gemboSays(2, nil, "gembo: -json needs -yes"), nil
		}
		if err := w.resume(); err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, map[string]any{"halted": false, "resumed": true}, ""), nil
	}
	return gemboSays(2, nil, "gembo: unknown command "+name), nil
}

// gemboWait waits on the world's clock until the position is what is wanted, will
// not be, or the time is up.
func (w *world) gemboWait(ctx context.Context, id string, want domain.PositionStatus, timeout time.Duration) (GemboResult, error) {
	deadline := w.clock.Now().Add(timeout)
	for {
		p, err := w.Position(ctx, id)
		if err != nil {
			return gemboAPIError(err), nil
		}
		if w.f.gemboSaysClosed && want == domain.PositionStatusClosed {
			p.Status, p.CloseReason = domain.PositionStatusClosed, domain.CloseReasonNormal
		}
		var why string
		opening := p.Status == domain.PositionStatusPending || p.Status == domain.PositionStatusOpening
		switch {
		case p.Status == want:
			return gemboSays(0, p, ""), nil
		case want == domain.PositionStatusFailed && !opening:
			why = "it will not fail: it is past opening"
		case want != domain.PositionStatusFailed && p.Status == domain.PositionStatusFailed:
			why = "it failed: " + p.ErrorMessage
		case want == domain.PositionStatusOpen && !opening:
			why = "it will not open by itself"
		case !w.clock.Now().Before(deadline):
			why = fmt.Sprintf("still %s after %s", p.Status, timeout)
		}
		if why != "" {
			return gemboSays(1, p, fmt.Sprintf("gembo: position %s is not %s: %s", id, want, why)), nil
		}
		if err := w.clock.Sleep(ctx, 2*time.Second); err != nil {
			return GemboResult{}, err
		}
	}
}

// marketData is one venue's list of markets, tickers or funding rates, as gembo
// prints it.
func (w *world) marketData(kind, venue string) any {
	views := w.snapshot().Venues[venue]
	markets := []domain.Market{}
	tickers := []e2epublic.TickerView{}
	funding := []e2epublic.FundingView{}
	for _, symbol := range slices.Sorted(maps.Keys(views)) {
		v := views[symbol]
		markets = append(markets, v.Market)
		tickers = append(tickers, v.Ticker)
		if v.Funding != nil {
			funding = append(funding, *v.Funding)
		}
	}
	switch kind {
	case "markets":
		return markets
	case "tickers":
		return tickers
	}
	return funding
}

// gemboSays is an end of a command: its exit status, what it printed as JSON, if
// anything, and what it said on stderr.
func gemboSays(code int, stdout any, stderr string) GemboResult {
	res := GemboResult{Code: code}
	if stdout != nil {
		raw, err := json.Marshal(stdout)
		if err != nil {
			panic(err)
		}
		res.Stdout = append(raw, '\n')
	}
	if stderr != "" {
		res.Stderr = []byte(stderr + "\n")
	}
	return res
}

// gemboAPIError is a command that failed as gembo -json reports it: an error
// object on stdout, and the same in words on stderr.
func gemboAPIError(err error) GemboResult {
	printed := map[string]any{"message": err.Error()}
	var ae *APIError
	if errors.As(err, &ae) {
		printed = map[string]any{"message": ae.Message, "code": ae.Code, "status": ae.Status}
	}
	return gemboSays(1, map[string]any{"error": printed}, "gembo: "+err.Error())
}
