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
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2epublic"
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

// GemboExec runs a command of the CLI, the binary at that path, with these
// arguments, this environment and this standard input, and nothing else of the
// run's. An error is a command that did not run to its end; one that exited with
// any status is not an error.
type GemboExec func(ctx context.Context, binary string, env, args []string, stdin string) (GemboResult, error)

// GemboCLI drives the gembo binary the way a script does (issue #119): -api
// names the API, -json is on stdout, the exit status is the verdict, a password
// or a key goes in on stdin, and the session is kept in a directory of its own.
// It sends no order: what it asks for goes through the API and then the order
// guard, as anything an operator asks for does. Halting and resuming it asks of
// gembo-admin (WithAdminCLI).
type GemboCLI struct {
	exec GemboExec
	// binary is the program run, and api the address it goes to.
	binary, api string
	// adminBinary is gembo-admin, and admin the admin API's address, where halt
	// and resume go.
	adminBinary, admin string
	env                []string

	mu   sync.Mutex
	sent map[string]string // position ID -> the offer version that was sent
}

// GemboOption changes how a GemboCLI runs.
type GemboOption func(*GemboCLI)

// WithAdminCLI names the gembo-admin binary and the admin API, which halt and
// resume go to (issues #398, #401).
func WithAdminCLI(binary, url string) GemboOption {
	return func(g *GemboCLI) { g.adminBinary, g.admin = binary, url }
}

// staff is gembo-admin going to the admin API. It keeps its session in the same
// directory, in a file of its own.
func (g *GemboCLI) staff() (*GemboCLI, error) {
	if g.admin == "" {
		return nil, errors.New("this run has no admin API to halt or resume through")
	}
	return &GemboCLI{exec: g.exec, binary: g.adminBinary, api: g.admin, env: g.env}, nil
}

// program is what the binary is called, for an error to name.
func (g *GemboCLI) program() string { return filepath.Base(g.binary) }

// WithGemboExec replaces the running of the binary, for a test.
func WithGemboExec(e GemboExec) GemboOption {
	return func(g *GemboCLI) { g.exec = e }
}

// NewGemboCLI returns the gembo binary at path, going to the API at apiURL and
// keeping its session in configDir, an absolute path. That variable is the whole
// environment it gets: the keys of the test accounts are not in it.
func NewGemboCLI(path, apiURL, configDir string, opts ...GemboOption) *GemboCLI {
	g := &GemboCLI{exec: execGembo, binary: path, api: apiURL, env: []string{"GEMBO_CONFIG_DIR=" + configDir}}
	for _, o := range opts {
		o(g)
	}
	return g
}

func execGembo(ctx context.Context, binary string, env, args []string, stdin string) (GemboResult, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	// Never nil, which would hand the child this process's environment.
	cmd.Env = append([]string{}, env...)
	cmd.Stdin = strings.NewReader(stdin)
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

// ---- running a command -------------------------------------------------------

// invocation is one command and how it ended.
type invocation struct {
	// program is the binary that ran, and name the command without its flags and
	// arguments, like "positions show".
	program, name string
	GemboResult
}

func (g *GemboCLI) run(ctx context.Context, timeout time.Duration, stdin, name string, args ...string) (invocation, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	line := append([]string{"-api", g.api, "-json"}, strings.Fields(name)...)
	res, err := g.exec(ctx, g.binary, g.env, append(line, args...), stdin)
	inv := invocation{program: g.program(), name: name, GemboResult: res}
	if err != nil {
		return inv, fmt.Errorf("run %s %s: %w", inv.program, name, err)
	}
	return inv, nil
}

// printedError is what gembo -json prints, instead of an answer, for a command
// that failed. Status and Code are the API's, and are empty when the failure was
// not an answer of the API.
type printedError struct {
	Message string `json:"message"`
	Code    string `json:"code"`
	Status  int    `json:"status"`
}

// printedError returns the error gembo printed on stdout, or nil when it printed
// none.
func (i invocation) printedError() *printedError {
	var out struct {
		Error *printedError `json:"error"`
	}
	if i.Code == 0 || json.Unmarshal(i.Stdout, &out) != nil {
		return nil
	}
	return out.Error
}

// failure is the error of a command that exited with a status the run has no use
// for, with what it said. An answer of the API that gembo reported is in it as an
// *APIError.
func (i invocation) failure() error {
	if p := i.printedError(); p != nil && p.Status != 0 {
		return fmt.Errorf("%s %s exited %d: %w", i.program, i.name, i.Code, &APIError{Status: p.Status, Code: p.Code, Message: clip(p.Message)})
	}
	said := clip(string(i.Stderr))
	if said == "" {
		said = "it said nothing on stderr"
	}
	return fmt.Errorf("%s %s exited %d: %s", i.program, i.name, i.Code, said)
}

// read decodes stdout, which -json makes exactly one JSON value.
func (i invocation) read(out any) error {
	dec := json.NewDecoder(bytes.NewReader(i.Stdout))
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%s %s exited %d and did not print the JSON expected: %w: %q", i.program, i.name, i.Code, err, clip(string(i.Stdout)))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s %s printed more than one JSON value: %q", i.program, i.name, clip(string(i.Stdout)))
	}
	return nil
}

// do runs a command that must exit 0, and reads what it printed into out.
func (g *GemboCLI) do(ctx context.Context, out any, name string, args ...string) error {
	return g.feed(ctx, "", out, name, args...)
}

// feed is do for a command that reads something from stdin.
func (g *GemboCLI) feed(ctx context.Context, stdin string, out any, name string, args ...string) error {
	inv, err := g.run(ctx, gemboCommandTimeout, stdin, name, args...)
	if err != nil {
		return err
	}
	if inv.Code != 0 {
		return inv.failure()
	}
	return inv.read(out)
}

// ask runs a command whose exit status is also its answer: it prints the JSON and
// exits 0 when yes says so of what it printed, and 1 when not. Any other end, an
// error printed instead of an answer, and an exit status that says otherwise than
// the JSON, is a failure.
func (g *GemboCLI) ask(ctx context.Context, out any, yes func() bool, name string, args ...string) error {
	inv, err := g.run(ctx, gemboCommandTimeout, "", name, args...)
	if err != nil {
		return err
	}
	if (inv.Code != 0 && inv.Code != 1) || len(bytes.TrimSpace(inv.Stdout)) == 0 || inv.printedError() != nil {
		return inv.failure()
	}
	if err := inv.read(out); err != nil {
		return err
	}
	if said := yes(); said != (inv.Code == 0) {
		return fmt.Errorf("%s %s exited %d, which what it printed contradicts: %s", inv.program, name, inv.Code, clip(string(inv.Stdout)))
	}
	return nil
}

// ---- the API, the sign-in and the keys ----------------------------------------

// Health is `gembo health`, or `gembo-admin health` of the admin API.
func (g *GemboCLI) Health(ctx context.Context) error {
	var out struct {
		Status string `json:"status"`
	}
	if err := g.do(ctx, &out, "health"); err != nil {
		return err
	}
	if out.Status != "ok" {
		return fmt.Errorf("%s health exited 0 and printed status %q", g.program(), out.Status)
	}
	return nil
}

// SignIn is `gembo auth login`, with the password on stdin.
func (g *GemboCLI) SignIn(ctx context.Context, email, password string) error {
	var out struct {
		Email string `json:"email"`
	}
	if err := g.feed(ctx, password+"\n", &out, "auth login", "-email", email, "-password-stdin"); err != nil {
		return err
	}
	if out.Email != email {
		return fmt.Errorf("%s auth login exited 0 and signed in %q", g.program(), out.Email)
	}
	return nil
}

// SignInStaff is `gembo-admin auth login` at the admin API, which has a sign-in of
// its own. Without an admin API there is nothing to sign in to.
func (g *GemboCLI) SignInStaff(ctx context.Context, email, password string) error {
	if g.admin == "" {
		return nil
	}
	staff, err := g.staff()
	if err != nil {
		return err
	}
	return staff.SignIn(ctx, email, password)
}

// AddCredential is `gembo credentials add`: it stores a venue's key as the
// default of its exchange, and returns the stored credential's ID. The key and
// secret go in on stdin, so that they are in no argument list.
func (g *GemboCLI) AddCredential(ctx context.Context, cred domain.ExchangeCredential) (string, error) {
	secrets := cred.APIKey + "\n" + cred.APISecret + "\n"
	if cred.Passphrase != "" {
		secrets += cred.Passphrase + "\n"
	}
	var out struct {
		ID         string `json:"id"`
		ExchangeID string `json:"exchange_id"`
	}
	err := g.feed(ctx, secrets, &out, "credentials add",
		"-exchange", cred.ExchangeID, "-title", "e2e-private "+cred.ExchangeID, "-default", "-secrets-stdin")
	if err != nil {
		return "", err
	}
	if out.ID == "" || out.ExchangeID != cred.ExchangeID {
		return "", fmt.Errorf("gembo credentials add exited 0 and printed credential %q of %q", out.ID, out.ExchangeID)
	}
	return out.ID, nil
}

// ---- market data ---------------------------------------------------------------

// Markets is `gembo markets EXCHANGE`: every contract.
func (g *GemboCLI) Markets(ctx context.Context, venue string) ([]domain.Market, error) {
	var out []domain.Market
	err := g.do(ctx, &out, "markets", venue)
	return out, err
}

// Tickers is `gembo tickers EXCHANGE`: every quote, with the API's judgement of
// it.
func (g *GemboCLI) Tickers(ctx context.Context, venue string) ([]e2epublic.TickerView, error) {
	var out []e2epublic.TickerView
	err := g.do(ctx, &out, "tickers", venue)
	return out, err
}

// FundingRates is `gembo funding-rates EXCHANGE`: every rate.
func (g *GemboCLI) FundingRates(ctx context.Context, venue string) ([]e2epublic.FundingView, error) {
	var out []e2epublic.FundingView
	err := g.do(ctx, &out, "funding-rates", venue)
	return out, err
}

// ---- positions ----------------------------------------------------------------

// sizeArgs are the flags that preflight and open share.
func sizeArgs(req OpenRequest) []string {
	args := []string{
		"-symbol", req.Symbol, "-long", req.Long, "-short", req.Short,
		"-size-type", string(domain.SizeTypeQuantity), "-size", req.Quantity.String(),
		"-leverage", strconv.Itoa(req.Leverage),
	}
	if !req.MaxImpact.IsZero() {
		args = append(args, "-max-impact", req.MaxImpact.String())
	}
	return args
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
	inv, err := g.run(ctx, gemboCommandTimeout, "", "positions open", args...)
	if err != nil {
		return domain.Position{}, err
	}
	var out struct {
		Preflight   *preflightReply   `json:"preflight"`
		Opportunity *domain.Arbitrage `json:"opportunity"`
		Position    *domain.Position  `json:"position"`
	}
	readErr := inv.read(&out)
	var p domain.Position
	if out.Position != nil {
		p = *out.Position
	}
	// gembo sends the offer it showed, when it has an identity.
	if p.ID != "" && out.Opportunity != nil && out.Opportunity.OfferKey != "" {
		g.mu.Lock()
		if g.sent == nil {
			g.sent = map[string]string{}
		}
		g.sent[p.ID] = out.Opportunity.Version
		g.mu.Unlock()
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

// OfferSent is the version gembo sent with the open of this position.
func (g *GemboCLI) OfferSent(positionID string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sent[positionID]
}

// Deal is `gembo deals show`.
func (g *GemboCLI) Deal(ctx context.Context, id string) (domain.DealTrace, error) {
	var out domain.DealTrace
	err := g.do(ctx, &out, "deals show", id)
	return out, err
}

// FundingOpportunities is `gembo opportunities funding`: every row.
func (g *GemboCLI) FundingOpportunities(ctx context.Context) ([]domain.Arbitrage, error) {
	var out []domain.Arbitrage
	err := g.do(ctx, &out, "opportunities funding")
	return out, err
}

// Arm is `gembo deals arm`. It names no credential, as Open does not. A deal
// that gembo printed is returned also with an error, so that the run knows of it.
func (g *GemboCLI) Arm(ctx context.Context, req ArmRequest) (domain.Deal, error) {
	args := append(sizeArgs(req.OpenRequest), "-yes",
		"-min-net-apr="+req.MinNetAPR.String(), "-expires-in="+req.ExpiresIn.String())
	inv, err := g.run(ctx, gemboCommandTimeout, "", "deals arm", args...)
	if err != nil {
		return domain.Deal{}, err
	}
	var out struct {
		Preflight *preflightReply `json:"preflight"`
		Deal      *domain.Deal    `json:"deal"`
	}
	readErr := inv.read(&out)
	var d domain.Deal
	if out.Deal != nil {
		d = *out.Deal
	}
	switch {
	case inv.Code != 0:
		return d, inv.failure()
	case readErr != nil:
		return d, readErr
	case d.ID == "" || d.State != domain.DealStateArmed:
		return d, fmt.Errorf("gembo deals arm exited 0 and printed deal %q as %q", d.ID, d.State)
	}
	return d, nil
}

// CancelDeal is `gembo deals cancel`.
func (g *GemboCLI) CancelDeal(ctx context.Context, id string) error {
	var d domain.Deal
	if err := g.do(ctx, &d, "deals cancel", "-yes", id); err != nil {
		return err
	}
	if d.ID != id || d.State != domain.DealStateCancelled {
		return fmt.Errorf("gembo deals cancel %s printed deal %q as %q", id, d.ID, d.State)
	}
	return nil
}

// ruleArgs are the flags that state rules and their terms. Only what is stated
// is passed, so that a change keeps the rest.
func ruleArgs(req RulesRequest) []string {
	var args []string
	for _, rule := range req.Enter {
		args = append(args, "-enter="+rule)
	}
	for _, rule := range req.Exit {
		args = append(args, "-exit="+rule)
	}
	for _, rule := range req.ExitAll {
		args = append(args, "-exit-all="+rule)
	}
	if !req.Chunk.IsZero() {
		args = append(args, "-chunk="+req.Chunk.String())
	}
	if !req.ExitChunk.IsZero() {
		args = append(args, "-exit-chunk="+req.ExitChunk.String())
	}
	if req.ConfirmFor > 0 {
		args = append(args, "-confirm-for="+req.ConfirmFor.String())
	}
	if !req.StopLoss.IsZero() {
		args = append(args, "-stop-loss-spread="+req.StopLoss.String())
	}
	if req.MaxHold > 0 {
		args = append(args, "-max-hold="+req.MaxHold.Truncate(time.Second).String())
	}
	if req.AtMaxHold != "" {
		args = append(args, "-at-max-hold="+string(req.AtMaxHold))
	}
	return args
}

// ArmRules is `gembo deals arm` with entry rules. A deal that gembo printed is
// returned also with an error, so that the run knows of it.
func (g *GemboCLI) ArmRules(ctx context.Context, req RulesRequest) (domain.Deal, domain.WorkOrder, error) {
	open := req.OpenRequest
	open.StopLoss, open.MaxHold = decimal.Zero, 0 // they are of the exit rules
	args := append(sizeArgs(open), "-yes", "-expires-in="+req.ExpiresIn.String())
	inv, err := g.run(ctx, gemboCommandTimeout, "", "deals arm", append(args, ruleArgs(req)...)...)
	if err != nil {
		return domain.Deal{}, domain.WorkOrder{}, err
	}
	var out struct {
		Preflight *preflightReply `json:"preflight"`
		Deal      *struct {
			domain.Deal
			WorkOrder *domain.WorkOrder `json:"work_order"`
		} `json:"deal"`
	}
	readErr := inv.read(&out)
	var (
		d domain.Deal
		w domain.WorkOrder
	)
	if out.Deal != nil {
		d = out.Deal.Deal
		if out.Deal.WorkOrder != nil {
			w = *out.Deal.WorkOrder
		}
	}
	switch {
	case inv.Code != 0:
		return d, w, inv.failure()
	case readErr != nil:
		return d, w, readErr
	case d.ID == "" || d.State != domain.DealStateArmed || w.ID == "":
		return d, w, fmt.Errorf("gembo deals arm exited 0 and printed deal %q as %q with work order %q", d.ID, d.State, w.ID)
	}
	return d, w, nil
}

// workOrder runs a command that prints a work order.
func (g *GemboCLI) workOrder(ctx context.Context, name string, args ...string) (domain.WorkOrder, error) {
	var w domain.WorkOrder
	if err := g.do(ctx, &w, name, args...); err != nil {
		return domain.WorkOrder{}, err
	}
	if w.ID == "" {
		return w, fmt.Errorf("gembo %s exited 0 and printed no work order", name)
	}
	return w, nil
}

// Rules is `gembo rules show`.
func (g *GemboCLI) Rules(ctx context.Context, orderID string) (domain.WorkOrder, error) {
	return g.workOrder(ctx, "rules show", orderID)
}

// AddRules is `gembo rules add`.
func (g *GemboCLI) AddRules(ctx context.Context, positionID string, req RulesRequest) (domain.WorkOrder, error) {
	return g.workOrder(ctx, "rules add", append([]string{"-yes", positionID}, ruleArgs(req)...)...)
}

// ChangeRules is `gembo rules change`.
func (g *GemboCLI) ChangeRules(ctx context.Context, orderID string, req RulesRequest) (domain.WorkOrder, error) {
	return g.workOrder(ctx, "rules change", append([]string{"-yes", orderID}, ruleArgs(req)...)...)
}

// CancelRules is `gembo rules cancel`.
func (g *GemboCLI) CancelRules(ctx context.Context, orderID, side string) (domain.WorkOrder, error) {
	return g.workOrder(ctx, "rules cancel", "-yes", "-side", side, orderID)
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

// AutoMargin is `gembo positions auto-margin`: it shows a position's automatic
// top-up, or with set "on" or "off" changes it.
func (g *GemboCLI) AutoMargin(ctx context.Context, id string, req AutoMarginRequest) (domain.MarginTopUpSettings, error) {
	args := []string{id}
	if req.Set != "" {
		args = append(args, req.Set)
	}
	if req.Set == "on" {
		args = append(args, "-trigger", req.TriggerPct, "-target", req.TargetPct, "-yes")
		if req.Now {
			args = append(args, "-now")
		}
	}
	var out domain.MarginTopUpSettings
	if err := g.do(ctx, &out, "positions auto-margin", args...); err != nil {
		return domain.MarginTopUpSettings{}, err
	}
	if out.PositionID != id {
		return out, fmt.Errorf("gembo positions auto-margin %s printed position %q", id, out.PositionID)
	}
	return out, nil
}

// MarginClose is `gembo positions margin-close`: it shows whether a position is
// closed before a liquidation, or with set "on" or "off" changes it.
func (g *GemboCLI) MarginClose(ctx context.Context, id string, req MarginCloseRequest) (domain.MarginCloseSettings, error) {
	args := []string{id}
	if req.Set != "" {
		args = append(args, req.Set)
	}
	if req.Set == "on" {
		args = append(args, "-trigger", req.TriggerPct, "-yes")
		if req.Now {
			args = append(args, "-now")
		}
	}
	var out domain.MarginCloseSettings
	if err := g.do(ctx, &out, "positions margin-close", args...); err != nil {
		return domain.MarginCloseSettings{}, err
	}
	if out.PositionID != id {
		return out, fmt.Errorf("gembo positions margin-close %s printed position %q", id, out.PositionID)
	}
	return out, nil
}

// MarginTransfers are the margin transfers `gembo positions show` prints.
func (g *GemboCLI) MarginTransfers(ctx context.Context, id string) ([]domain.MarginTransfer, error) {
	var out struct {
		Transfers []domain.MarginTransfer `json:"margin_transfers"`
	}
	if err := g.do(ctx, &out, "positions show", id); err != nil {
		return nil, err
	}
	return out.Transfers, nil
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

// Wait is `gembo positions wait`: until the position is open, closed or failed.
// gembo exits 1 at once for a position that will not get there, and says why.
func (g *GemboCLI) Wait(ctx context.Context, id string, want domain.PositionStatus, timeout time.Duration) (domain.Position, error) {
	inv, err := g.run(ctx, timeout+gemboWaitGrace, "", "positions wait", "-for", string(want), "-timeout", timeout.String(), id)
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

// Funding is `gembo positions funding`: each funding payment recorded for a
// position.
func (g *GemboCLI) Funding(ctx context.Context, id string) ([]domain.FundingPayment, error) {
	var out []domain.FundingPayment
	err := g.do(ctx, &out, "positions funding", id)
	return out, err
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
		v.ArmedEntry, v.ExitOrder = s.Settings.Automatic.ArmedEntry, s.Settings.Automatic.ExitOrder
		v.MarginTopUp, v.TopUpCaps = s.Settings.Automatic.MarginTopUp, s.Settings.Caps.MarginTopUp
		v.MarginClose = s.Settings.Automatic.MarginClose
		v.MaxOrderNotional, v.MaxLegNotional = s.Settings.Caps.MaxOrderNotional, s.Settings.Caps.MaxLegNotional
	}
	return v, nil
}

// Halt is `gembo-admin halt`.
func (g *GemboCLI) Halt(ctx context.Context, reason string) error {
	staff, err := g.staff()
	if err != nil {
		return err
	}
	var out struct {
		Halted bool `json:"halted"`
	}
	if err := staff.do(ctx, &out, "halt", "-note", reason, "-yes"); err != nil {
		return err
	}
	if !out.Halted {
		return errors.New("gembo-admin halt exited 0 and printed a kill switch that is off")
	}
	return nil
}

// Resume is `gembo-admin resume`.
func (g *GemboCLI) Resume(ctx context.Context) error {
	staff, err := g.staff()
	if err != nil {
		return err
	}
	// halted starts true, so that a reply that does not say is not read as off.
	out := struct {
		Halted bool `json:"halted"`
	}{Halted: true}
	if err := staff.do(ctx, &out, "resume", "-yes"); err != nil {
		return err
	}
	if out.Halted {
		return errors.New("gembo-admin resume exited 0 and printed a kill switch that is still on")
	}
	return nil
}
