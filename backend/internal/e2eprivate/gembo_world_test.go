package e2eprivate

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
)

// gembo is the world's gembo binary: it takes the command lines GemboCLI runs and
// prints and exits as the real one does, from what the world holds. That GemboCLI
// and the real binary agree is checked against the API's real handlers, in
// internal/service/api (TestGemboCLIDriverOfTheE2E...).
func (w *world) gembo(ctx context.Context, _, args []string) (GemboResult, error) {
	if err := ctx.Err(); err != nil {
		return GemboResult{}, err
	}
	if len(args) < 2 || args[0] != "-json" {
		return gemboSays(2, nil, "gembo: want -json and a command"), nil
	}
	name, rest := args[1], args[2:]
	if (name == "positions" || name == "pnl") && len(rest) > 0 {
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
	status, reason, want := str("status"), str("reason"), str("for")
	_, _ = str("from"), str("to")
	leverage := fs.Int("leverage", 0, "")
	maxHold := fs.Duration("max-hold", 0, "")
	timeout := fs.Duration("timeout", 0, "")
	yes := fs.Bool("yes", false, "")
	if err := fs.Parse(args); err != nil {
		return gemboSays(2, nil, "gembo: "+err.Error()), nil
	}
	id := fs.Arg(0)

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
			Target: number(*target), StopLoss: number(*stop), MaxHold: *maxHold,
		}
	}
	preflight := map[string]any{"can_open": true, "errors": []any{}}

	switch name {
	case "positions preflight":
		request()
		return gemboSays(0, preflight, ""), nil

	case "positions open":
		if !*yes {
			return gemboSays(2, nil, "gembo: -json needs -yes"), nil
		}
		if w.halted && !w.f.gemboIgnoresKillSwitch {
			return gemboSays(1, map[string]any{"preflight": preflight, "position": nil},
				"gembo: order guard: kill switch is ON, so position-manager will not open this"), nil
		}
		p, err := w.create(request())
		if err != nil {
			return gemboAPIError(err), nil
		}
		if w.f.gemboLosesOpenReply {
			w.tick() // position-manager has opened it by the time anyone looks
			return gemboSays(1, nil, "gembo: Post \"/v1/positions\": connection reset by peer"), nil
		}
		return gemboSays(0, map[string]any{"preflight": preflight, "position": p}, ""), nil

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
		return gemboSays(0, map[string]any{"position": p, "orders": w.orders[id]}, ""), nil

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
		pnl, err := w.pnl(ctx, id)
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
		caps := config.OrderCaps{MaxOrderNotional: w.capUSD}
		if w.f.capOver {
			caps.MaxOrderNotional = decimal.NewFromInt(100)
		}
		return gemboSays(0, map[string]any{
			"settings": map[string]any{
				"env": "ci", "mode": w.mode, "caps": caps,
				"automatic": config.AutomaticPaths{AutoClose: !w.f.autoPathsOff, Rebalance: true, SpreadMonitor: true, Reconcile: true},
			},
			"kill_switch":                domain.KillSwitch{Halted: w.halted},
			"position_manager_listening": !w.f.listenNever,
		}, ""), nil

	case "halt":
		if err := w.Halt(ctx, *reason); err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, domain.KillSwitch{Halted: true, Reason: *reason}, ""), nil

	case "resume":
		if err := w.resume(); err != nil {
			return gemboAPIError(err), nil
		}
		return gemboSays(0, domain.KillSwitch{}, ""), nil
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
		switch {
		case p.Status == want:
			return gemboSays(0, p, ""), nil
		case p.Status == domain.PositionStatusFailed:
			why = "it failed: " + p.ErrorMessage
		case want == domain.PositionStatusOpen && p.Status != domain.PositionStatusPending && p.Status != domain.PositionStatusOpening:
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

func gemboAPIError(err error) GemboResult {
	var ae *APIError
	if errors.As(err, &ae) {
		return gemboSays(1, nil, fmt.Sprintf("gembo: api %s (HTTP %d): %s", ae.Code, ae.Status, ae.Message))
	}
	return gemboSays(1, nil, "gembo: "+err.Error())
}
