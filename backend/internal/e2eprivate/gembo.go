package e2eprivate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

const (
	// gemboCommandTimeout bounds one command. positions open makes four requests,
	// and gembo gives each 30 s.
	gemboCommandTimeout = 2 * time.Minute
	// gemboWaitGrace is what positions wait gets on top of the time it was told to
	// wait, so that it is the one to say that the time is up.
	gemboWaitGrace = 30 * time.Second
)

// GemboResult is how one gembo command ended.
type GemboResult struct {
	Code           int
	Stdout, Stderr []byte
}

// GemboExec runs gembo with these arguments and this environment, and nothing
// else of the run's. An error is a command that did not run to its end; one that
// exited with any status is not an error.
type GemboExec func(ctx context.Context, env, args []string) (GemboResult, error)

// GemboCLI drives the gembo binary the way a script does (issue #119): -json on
// stdout, the exit status as the verdict, and the token in GEMBO_TOKEN, so that
// no session file is written. It sends no order: what it asks for goes through
// the API and then the order guard, as anything an operator asks for does.
type GemboCLI struct {
	exec GemboExec
	env  []string
}

// GemboOption changes how a GemboCLI runs.
type GemboOption func(*GemboCLI)

// WithGemboExec replaces the running of the binary, for a test.
func WithGemboExec(e GemboExec) GemboOption {
	return func(g *GemboCLI) { g.exec = e }
}

// NewGemboCLI returns the gembo binary at path, signed in with token to the API
// at apiURL. Those two variables are the whole environment it gets: the keys of
// the test accounts are not in it.
func NewGemboCLI(path, apiURL, token string, opts ...GemboOption) *GemboCLI {
	g := &GemboCLI{exec: execGembo(path), env: []string{"GEMBO_API_URL=" + apiURL, "GEMBO_TOKEN=" + token}}
	for _, o := range opts {
		o(g)
	}
	return g
}

func execGembo(path string) GemboExec {
	return func(ctx context.Context, env, args []string) (GemboResult, error) {
		cmd := exec.CommandContext(ctx, path, args...)
		// Never nil, which would hand the child this process's environment.
		cmd.Env = append([]string{}, env...)
		cmd.WaitDelay = 5 * time.Second
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		res := GemboResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
		var exit *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return res, ctx.Err()
		case errors.As(err, &exit) && exit.ExitCode() >= 0:
			res.Code = exit.ExitCode()
		case err != nil:
			return res, err
		}
		return res, nil
	}
}

// ---- running a command -------------------------------------------------------

// invocation is one command and how it ended.
type invocation struct {
	// name is the command without its flags and arguments, like "positions show".
	name string
	GemboResult
}

func (g *GemboCLI) run(ctx context.Context, timeout time.Duration, name string, args ...string) (invocation, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	line := append([]string{"-json"}, strings.Fields(name)...)
	res, err := g.exec(ctx, g.env, append(line, args...))
	inv := invocation{name: name, GemboResult: res}
	if err != nil {
		return inv, fmt.Errorf("run gembo %s: %w", name, err)
	}
	return inv, nil
}

// apiErrorLine is how gembo prints an answer of the API that is not a success.
var apiErrorLine = regexp.MustCompile(`api ([a-z0-9_]+) \(HTTP (\d{3})\): ([^\n]*)`)

// failure is the error of a command that exited with a status the run has no use
// for, with what it said. An answer of the API that gembo reported is in it as an
// *APIError.
func (i invocation) failure() error {
	said := clip(string(i.Stderr))
	if m := apiErrorLine.FindStringSubmatch(string(i.Stderr)); m != nil {
		status, err := strconv.Atoi(m[2])
		if err == nil {
			return fmt.Errorf("gembo %s exited %d: %w", i.name, i.Code, &APIError{Status: status, Code: m[1], Message: clip(m[3])})
		}
	}
	if said == "" {
		said = "it said nothing on stderr"
	}
	return fmt.Errorf("gembo %s exited %d: %s", i.name, i.Code, said)
}

// read decodes stdout, which -json makes exactly one JSON value.
func (i invocation) read(out any) error {
	dec := json.NewDecoder(bytes.NewReader(i.Stdout))
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("gembo %s exited %d and did not print the JSON expected: %w: %q", i.name, i.Code, err, clip(string(i.Stdout)))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("gembo %s printed more than one JSON value: %q", i.name, clip(string(i.Stdout)))
	}
	return nil
}

// do runs a command that must exit 0, and reads what it printed into out.
func (g *GemboCLI) do(ctx context.Context, out any, name string, args ...string) error {
	inv, err := g.run(ctx, gemboCommandTimeout, name, args...)
	if err != nil {
		return err
	}
	if inv.Code != 0 {
		return inv.failure()
	}
	return inv.read(out)
}

// ask runs a command whose exit status is also its answer: it prints the JSON and
// exits 0 when yes says so of what it printed, and 1 when not. Any other end,
// and an exit status that says otherwise than the JSON, is a failure.
func (g *GemboCLI) ask(ctx context.Context, out any, yes func() bool, name string, args ...string) error {
	inv, err := g.run(ctx, gemboCommandTimeout, name, args...)
	if err != nil {
		return err
	}
	if (inv.Code != 0 && inv.Code != 1) || len(bytes.TrimSpace(inv.Stdout)) == 0 {
		return inv.failure()
	}
	if err := inv.read(out); err != nil {
		return err
	}
	if said := yes(); said != (inv.Code == 0) {
		return fmt.Errorf("gembo %s exited %d, which what it printed contradicts: %s", name, inv.Code, clip(string(inv.Stdout)))
	}
	return nil
}

// ---- positions ----------------------------------------------------------------

// sizeArgs are the flags that preflight and open share.
func sizeArgs(req OpenRequest) []string {
	return []string{
		"-symbol", req.Symbol, "-long", req.Long, "-short", req.Short,
		"-size-type", string(domain.SizeTypeQuantity), "-size", req.Quantity.String(),
		"-leverage", strconv.Itoa(req.Leverage),
	}
}

// preflightReply is the part of the preflight the run reads.
type preflightReply struct {
	CanOpen bool `json:"can_open"`
	Errors  []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

func (r preflightReply) view() Preflight {
	pf := Preflight{CanOpen: r.CanOpen}
	for _, e := range r.Errors {
		pf.Problems = append(pf.Problems, e.Code+": "+e.Message)
	}
	return pf
}

// Preflight is `gembo positions preflight`, which exits 1 for an open it would
// not take.
func (g *GemboCLI) Preflight(ctx context.Context, req OpenRequest) (Preflight, error) {
	var out preflightReply
	if err := g.ask(ctx, &out, func() bool { return out.CanOpen }, "positions preflight", sizeArgs(req)...); err != nil {
		return Preflight{}, err
	}
	return out.view(), nil
}

// Open is `gembo positions open`. It names no credential: gembo picks the one
// stored for each venue. A position that gembo printed is returned also with an
// error, so that the run knows of it.
func (g *GemboCLI) Open(ctx context.Context, req OpenRequest) (domain.Position, error) {
	args := append(sizeArgs(req), "-yes")
	if !req.Target.IsZero() {
		args = append(args, "-target-spread="+req.Target.String())
	}
	if !req.StopLoss.IsZero() {
		args = append(args, "-stop-loss-spread="+req.StopLoss.String())
	}
	if req.MaxHold > 0 {
		args = append(args, "-max-hold="+req.MaxHold.Truncate(time.Second).String())
	}
	inv, err := g.run(ctx, gemboCommandTimeout, "positions open", args...)
	if err != nil {
		return domain.Position{}, err
	}
	var out struct {
		Preflight *preflightReply  `json:"preflight"`
		Position  *domain.Position `json:"position"`
	}
	readErr := inv.read(&out)
	var p domain.Position
	if out.Position != nil {
		p = *out.Position
	}
	switch {
	case inv.Code != 0 && out.Preflight != nil && !out.Preflight.CanOpen:
		// gembo says why on stdout only here.
		return p, fmt.Errorf("%w; the preflight refuses it: %s", inv.failure(), strings.Join(out.Preflight.view().Problems, "; "))
	case inv.Code != 0:
		return p, inv.failure()
	case readErr != nil:
		return p, readErr
	case p.ID == "":
		return p, errors.New("gembo positions open exited 0 and printed no position")
	}
	return p, nil
}

// List is `gembo positions list`: every position, or those with these statuses.
func (g *GemboCLI) List(ctx context.Context, statuses ...domain.PositionStatus) ([]domain.Position, error) {
	var args []string
	if len(statuses) > 0 {
		names := make([]string, len(statuses))
		for i, s := range statuses {
			names[i] = string(s)
		}
		args = []string{"-status", strings.Join(names, ",")}
	}
	var out []domain.Position
	if err := g.do(ctx, &out, "positions list", args...); err != nil {
		return nil, err
	}
	return out, nil
}

// Show is `gembo positions show`: a position and its orders.
func (g *GemboCLI) Show(ctx context.Context, id string) (domain.Position, []domain.ExchangeOrder, error) {
	var out struct {
		Position domain.Position        `json:"position"`
		Orders   []domain.ExchangeOrder `json:"orders"`
	}
	if err := g.do(ctx, &out, "positions show", id); err != nil {
		return domain.Position{}, nil, err
	}
	if out.Position.ID != id {
		return domain.Position{}, nil, fmt.Errorf("gembo positions show %s printed position %q", id, out.Position.ID)
	}
	return out.Position, out.Orders, nil
}

// Close is `gembo positions close`.
func (g *GemboCLI) Close(ctx context.Context, id string) error {
	var p domain.Position
	if err := g.do(ctx, &p, "positions close", id); err != nil {
		return err
	}
	if p.ID != id {
		return fmt.Errorf("gembo positions close %s printed position %q", id, p.ID)
	}
	return nil
}

// Wait is `gembo positions wait`: until the position is open or closed. gembo
// exits 1 at once for a position that will not get there, and says why.
func (g *GemboCLI) Wait(ctx context.Context, id string, want domain.PositionStatus, timeout time.Duration) (domain.Position, error) {
	inv, err := g.run(ctx, timeout+gemboWaitGrace, "positions wait", "-for", string(want), "-timeout", timeout.String(), id)
	if err != nil {
		return domain.Position{}, err
	}
	var p domain.Position
	readErr := inv.read(&p)
	switch {
	case inv.Code != 0:
		return p, inv.failure()
	case readErr != nil:
		return p, readErr
	case p.ID != id || p.Status != want:
		return p, fmt.Errorf("gembo positions wait -for %s exited 0 and printed position %q as %q", want, p.ID, p.Status)
	}
	return p, nil
}

// ---- P&L ----------------------------------------------------------------------

// PnL is `gembo pnl show`, which exits 1 while the P&L misses something.
func (g *GemboCLI) PnL(ctx context.Context, id string) (domain.PositionPnL, error) {
	var out domain.PositionPnL
	err := g.ask(ctx, &out, func() bool { return out.Complete }, "pnl show", id)
	return out, err
}

// Reconciliation is `gembo pnl reconcile`, which exits 1 unless the ledgers agree.
func (g *GemboCLI) Reconciliation(ctx context.Context, id string) (domain.PositionReconciliation, error) {
	var out domain.PositionReconciliation
	err := g.ask(ctx, &out, func() bool { return out.Status == domain.ReconcileMatches }, "pnl reconcile", id)
	return out, err
}

// Equity is `gembo pnl equity` over today and yesterday (UTC), so that a run that
// crosses midnight is covered. It exits 1 unless every account and position of the
// period agrees with its ledger.
func (g *GemboCLI) Equity(ctx context.Context) (domain.LedgerReconciliation, error) {
	now := time.Now().UTC()
	q := url.Values{
		"from": {now.AddDate(0, 0, -1).Format(time.DateOnly)},
		"to":   {now.Format(time.DateOnly)},
	}
	var out domain.LedgerReconciliation
	agrees := func() bool {
		for _, a := range out.Accounts {
			if a.Status != domain.ReconcileMatches {
				return false
			}
		}
		return out.Differing+out.Incomplete == 0
	}
	err := g.ask(ctx, &out, agrees, "pnl equity", "-from", q.Get("from"), "-to", q.Get("to"))
	return out, err
}

// ---- order guard ----------------------------------------------------------------

// guardState is the part of the order guard's answer the run reads.
type guardState struct {
	Settings *struct {
		Env       config.Env            `json:"env"`
		Mode      orderguard.Mode       `json:"mode"`
		Automatic config.AutomaticPaths `json:"automatic"`
		Caps      config.OrderCaps      `json:"caps"`
	} `json:"settings"`
	KillSwitch               domain.KillSwitch `json:"kill_switch"`
	PositionManagerListening *bool             `json:"position_manager_listening"`
}

// Guard is `gembo guard`.
func (g *GemboCLI) Guard(ctx context.Context) (GuardView, error) {
	var s guardState
	if err := g.do(ctx, &s, "guard"); err != nil {
		return GuardView{}, err
	}
	v := GuardView{Halted: s.KillSwitch.Halted, Listening: s.PositionManagerListening != nil && *s.PositionManagerListening}
	if s.Settings != nil {
		v.Published = true
		v.Mode = s.Settings.Mode
		v.AutoClose, v.Rebalance = s.Settings.Automatic.AutoClose, s.Settings.Automatic.Rebalance
		v.SpreadMonitor, v.Reconcile = s.Settings.Automatic.SpreadMonitor, s.Settings.Automatic.Reconcile
		v.MaxOrderNotional = s.Settings.Caps.MaxOrderNotional
	}
	return v, nil
}

// Halt is `gembo halt`.
func (g *GemboCLI) Halt(ctx context.Context, reason string) error {
	var ks domain.KillSwitch
	if err := g.do(ctx, &ks, "halt", "-reason", reason); err != nil {
		return err
	}
	if !ks.Halted {
		return errors.New("gembo halt exited 0 and printed a kill switch that is off")
	}
	return nil
}

// Resume is `gembo resume`.
func (g *GemboCLI) Resume(ctx context.Context) error {
	// halted starts true, so that a reply that does not say is not read as off.
	ks := domain.KillSwitch{Halted: true}
	if err := g.do(ctx, &ks, "resume"); err != nil {
		return err
	}
	if ks.Halted {
		return errors.New("gembo resume exited 0 and printed a kill switch that is still on")
	}
	return nil
}
