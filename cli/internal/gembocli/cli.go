// Package gembocli is the two command lines of Gembo: gembo, the operator's, a
// client of the trading API (issue #71), and gembo-admin, staff's, a client of
// the admin API (issue #401).
//
// Each is a thin client: it signs in with the API's own authentication and calls
// its routes. It reads no database or Redis and reaches no venue, so every
// order gembo causes passes the API's checks and then position-manager's order
// guard. cmd/gembo and cmd/gembo-admin are the entry points; the README of each
// lists its commands.
package gembocli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

const defaultTimeout = 30 * time.Second

const usageText = `gembo: the operator's command line for Gembo's API.

Usage:
  gembo [-api NAME|URL] [-json] [-timeout 30s] <command> [flags] [arguments]

Commands:
  credentials list      the exchange accounts stored for you
  credentials add       store an exchange API key (-exchange, -title; secrets asked for, never a flag)
  credentials update ID change a stored account's title, default flag or key (-title, -default, -new-key)
  credentials remove ID forget a stored account and its key
  credentials check [ID]
                        whose account a key is of and what it may do, or of every key
  accounts list         the accounts at the venues, their keys, and what can be done with each
  accounts set ID       name an account, or say what its venue does not (-label, -kind, -master, -venue-name)
  accounts keys add     store a key that can only read (-exchange, -title, -master-of)
  accounts keys remove KEY_ID
                        forget a read-only key
  accounts transfer-keys add|remove
                        the key that may move money of an account, and cannot withdraw (-account, -title)
  wallets               what every wallet of every account holds, per coin
  wallets history       every move of money and each day's trading, and what was not read (-account, -kind, -coin)
  wallets purpose ID    say what a move was for (-clear removes it)
  wallets networks [COIN]
                        the routes of USDT and USDC between venues: open or why not, fee, minimum
  wallets addresses [COIN]
                        each account's deposit addresses, by verified network
  wallets move          have Gembo move a coin inside a venue: shows every call, asks, then MOVES MONEY
                        (-from, -to, -coin, -amount, -wait)
  wallets limits [set|clear]
                        what your moves are held to; without all four figures a coin is not moved
  wallets pause|resume  hold your moves, or let them go on
  transfers plan        how to move a coin between accounts by hand: network, fee, steps (-from, -to,
                        -coin, -amount); sends nothing
  transfers track|list|show|match|confirm|cancel
                        follow a move you make by hand until it arrives, or see one Gembo sends
  transfers continue|stop|resolve ID
                        a move Gembo sends: confirm what is left, send no more, or say what became of a call
  rebalance             how far each venue has drifted from your targets, and what would fix it
  rebalance set|clear   a coin's share per venue (-coin, -target VENUE=PCT)
  balances              what each account holds, and how old each reading is (-exchange, -all, -watch)
  exchanges             the exchanges the API serves market data for
  markets EXCHANGE      its contracts, or one: contract size, order limits, trading status
  tickers               bid, ask and last price, and each quote's age (-symbol, -limit, -watch)
  funding-rates EXCHANGE
                        funding rates, mark and index price, and their age (-symbol, -limit, -watch)
  opportunities funding funding-rate opportunities and what they paid (-symbol, -min-net-apr,
                        -min-paid-apr-7d, -max-against-7d, -sort, -watch)
  opportunities spread  price-spread opportunities (-exchange, -symbol, -min-net-spread, -max-age, -limit, -watch)
  opportunities simulate funding|spread
                        what a trade of a size would make; sends nothing
  positions preflight   check an open against both venues' limits; sends nothing
  positions open [REF]  preflight, show the edge, ask, then create a position (-min-net-apr, -min-net-spread,
                        -max-offer-age)
  positions list        list positions (-status, -symbol, -watch)
  positions show ID     one position and its orders (-watch)
  positions funding ID  each funding payment of a position, with the sums
  positions close ID    ask position-manager to close a position
  positions wait ID     wait until a position is closed, open or failed (-for, -timeout)
  positions increase ID QTY
                        ask for both legs to grow by QTY, in the base asset (-wait)
  positions reduce ID QTY
                        ask for both legs to shrink by QTY (-wait)
  positions add-margin -leg long|short ID AMOUNT
                        ask for isolated margin to be added to a leg (-wait)
  positions delete ID   remove a pending position, one that never opened; sends no order
  deals enter [REF]     open now, as a deal: the same command as positions open
  deals arm [REF]       a deal that waits: for an edge, or with -enter and -exit rules on funding and
                        spread, entered and exited in chunks
  deals cancel ID       cancel a deal that has not entered (proposed or armed); sends no order
  deals list            deals, newest first: the offer's edge, net, expected and captured (-state, -strategy, -from, -to)
  deals show ID         one deal by phase, from the offer accepted to the result (ID of the deal or position; -orders)
  deals report          expected against realized over many deals (-by strategy|venue|..., -from, -to)
  rules list            entry and exit orders that run by rules (-all)
  rules show ID         one of them: filled, each condition against its limit, what holds it (-watch)
  rules add POSITION_ID give an open position exit rules
  rules change ID       replace rules or their terms
  rules cancel ID       cancel the entry, the exit rules or both; sends no order (-side)
  pnl show ID           one position's net P&L: price, funding and fees, per leg (-fills)
  pnl summary           net P&L by UTC day, venue and strategy (-from, -to); -by close-reason adds hold time, -by venue entry slippage
  pnl recompute         compute the stored P&L again from the stored fills; asks no venue
  pnl reconcile ID      one position's P&L against what each venue's own ledger says (-entries)
  pnl equity            each account's equity change against the P&L of its positions (-from, -to)
  notifications list    the inbox: liquidations, failed closes, halts, positions opened and closed (-unread, -watch)
  notifications show ID one notification, with its figures and the error behind it
  notifications read ID...
                        mark notifications read (-all for every one)
  notifications channels list
                        where notifications are pushed besides the inbox, and how that goes
  notifications channels add webhook
                        post them to a webhook, signed; the URL is asked for, never a flag
  notifications channels update ID
                        change one, or switch it off or on
  notifications channels test ID
                        send a test and say whether it arrived
  notifications channels remove ID
                        remove one
  notifications liquidation-warnings
                        when a leg near liquidation is told about (-warn, -urgent)
  notifications rule-warnings
                        how near an entry or exit rule must be to be told as close (-funding, -spread)
  auth login            sign in to the API and keep the session (-email, -password-stdin)
  auth status           who is signed in to the API, and until when
  auth logout           end the stored token at the API, and forget it (-all, -everywhere)
  api add NAME URL      name an API
  api use NAME          make it the current API, for runs that name none
  api list              the named APIs, the current one marked, and who is signed in to each
  api current           the current API
  api remove NAME       forget a name
  guard                 the order guard: mode and caps, a platform halt and your own pause (-watch)
  trading status|pause|resume
                        your own trading: pause what opens or adds to your positions, or let it go on
  flatten               cancel waiting deals and ask for every open position to be closed (-wait to see it done)
  health                whether the API answers; needs no sign-in

-api, -json and -timeout go before the command; a command's own flags go before
its arguments: gembo -json positions list -status open
(credentials update and remove, deals cancel, and positions increase, reduce,
add-margin and delete take them on either side.)

With -json a command that fails prints why on stdout too, with the API's error
code when it gave one: {"error": {"message": ..., "code": ..., "status": ...}}.

-watch reads again every -interval (2s) until Ctrl-C. It only reads.

-api takes the name of an API or its address. Without it a command goes to the
current API ("gembo api use") and says so on stderr; with no current one,
nothing is sent. An address is https, or plain http only to this machine.

Staff's commands (halt, resume, flush and guard totals) are gembo-admin's, a
program of its own, which speaks to the admin API alone. gembo has none of them.

Sign in once with "gembo auth login". The session is kept for that API in your
config directory and lasts as long as the API's token (24 hours by default). A password is
never read from a flag or the environment, so that none reaches a shell history
or a process list. A script signs in with -password-stdin, and names its API
with -api.
  GEMBO_CONFIG_DIR   where sessions and named APIs are kept (default: gembo in the user config directory)

Exit status: 0 done, 1 failed or not confirmed, 2 wrong usage.
Run "gembo <command> -h" for the flags of a command.
`

const adminUsageText = `gembo-admin: the command line of Gembo's staff, a client of the admin API.

Usage:
  gembo-admin [-api NAME|URL] [-json] [-timeout 30s] <command> [flags] [arguments]

Commands:
  halt                  stop what opens or adds to a position, for every user (-kind, -message, -back)
  halt change|show|history
                        change what users are told, or see the halt and every earlier one
  resume                end the halt, after saying what can then open
  flush                 delete the market data Gembo keeps in Redis, for every user
  guard totals          what is in use of the order guard's caps, over all users (-watch)
  auth login            sign in to the admin API and keep the session (-email, -password-stdin)
  auth status           who is signed in to the API, and until when
  auth logout           end the stored token at the API, and forget it (-all, -everywhere)
  api add NAME URL      name an admin API
  api use NAME          make it the current API, for runs that name none
  api list              the named APIs, the current one marked, and who is signed in to each
  api current           the current API
  api remove NAME       forget a name
  health                whether the admin API answers; needs no sign-in

-api, -json and -timeout go before the command; a command's own flags go before
its arguments: gembo-admin -json halt show

With -json a command that fails prints why on stdout too, with the API's error
code when it gave one: {"error": {"message": ..., "code": ..., "status": ...}}.

gembo-admin speaks to the admin API alone, which is an API of its own, on an
address of its own: it signs in to no other. It has no command of trading; those
are gembo's.

-api takes the name of an API or its address. Without it a command goes to the
current API ("gembo-admin api use") and says so on stderr; with no current one,
nothing is sent. An address is https, or plain http only to this machine.

Sign in once with "gembo-admin auth login". The session is kept for that API in
your config directory, apart from gembo's, and lasts as long as the API's token.
A password is never read from a flag or the environment. A script signs in with
-password-stdin, and names its API with -api.
  GEMBO_CONFIG_DIR   where sessions and named APIs are kept (default: gembo in the user config directory)

Exit status: 0 done, 1 failed or not confirmed, 2 wrong usage.
Run "gembo-admin <command> -h" for the flags of a command.
`

// Process is what Run reads and writes, so that a test needs no process.
type Process struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Getenv func(string) string

	// ReadPassword reads a line from the terminal without echoing it. It is set
	// only when stdin is a terminal: nil means a password can only come from
	// stdin, with -password-stdin.
	ReadPassword func() (string, error)
	// UserConfigDir is where a user's configuration goes, os.UserConfigDir for
	// the binary. Nil, and GEMBO_CONFIG_DIR unset, leaves nowhere to keep a
	// session or a named API: a test is never signed in, or pointed anywhere, by
	// the machine it runs on.
	UserConfigDir func() (string, error)
	// Now is the time on this machine. Nil is time.Now.
	Now func() time.Time
	// StdoutIsTerminal is that -watch may redraw the screen. Otherwise it
	// appends, and writes no escape codes.
	StdoutIsTerminal bool
}

// usageError is a wrong command line, which exits 2 and says how to ask for help.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}

var (
	// errAborted is an operator who did not confirm: nothing was sent.
	errAborted = errors.New("not confirmed, nothing was sent")
	// errReported is a failure that has already been printed.
	errReported = errors.New("failed")
	// errHelp is a command whose help was asked for and has been printed.
	errHelp = flag.ErrHelp
)

type app struct {
	prog   *program
	p      Process
	stdin  *bufio.Reader
	asJSON bool
	now    func() time.Time

	// apiFlag is -api, and apiFlagSet whether it was given at all.
	apiFlag    string
	apiFlagSet bool
	// target is the API of this run, nil until chooseAPI has settled it.
	target *apiTarget

	timeout time.Duration
	client  *apiClient

	// stdout is p.Stdout, which knows whether anything has been printed.
	stdout *trackedWriter

	// writeErr is the first failure to write to stdout or stderr.
	writeErr error
}

// Run executes one command line of gembo and returns the exit status.
func Run(ctx context.Context, args []string, p Process) int {
	return run(ctx, args, p, gemboProgram())
}

// RunAdmin is Run for gembo-admin.
func RunAdmin(ctx context.Context, args []string, p Process) int {
	return run(ctx, args, p, adminProgram())
}

func run(ctx context.Context, args []string, p Process, prog *program) int {
	if p.Stdin == nil {
		p.Stdin = strings.NewReader("")
	}
	if p.Getenv == nil {
		p.Getenv = func(string) string { return "" }
	}
	if p.Now == nil {
		p.Now = time.Now
	}
	stdout := &trackedWriter{w: p.Stdout}
	p.Stdout = stdout
	a := &app{prog: prog, p: p, stdin: bufio.NewReader(p.Stdin), stdout: stdout, now: p.Now}

	fs := a.flags(prog.name, "", "")
	fs.StringVar(&a.apiFlag, "api", "", "the API: a name or an address (without it: the current API)")
	fs.BoolVar(&a.asJSON, "json", false, "print the API's data, or why the command failed, as JSON and nothing else; commands that ask first then need -yes")
	fs.DurationVar(&a.timeout, "timeout", defaultTimeout, "how long one request may take")
	rest, err := a.parse(fs, args)
	fs.Visit(func(f *flag.Flag) { a.apiFlagSet = a.apiFlagSet || f.Name == "api" })
	if err == nil {
		if len(rest) == 0 {
			err = usagef("no command given")
		} else {
			err = a.dispatch(ctx, rest)
		}
	}
	// A result that could not be written, to a closed pipe say, did not reach
	// the operator, so it is not a success.
	if err == nil && a.writeErr != nil {
		err = fmt.Errorf("write output: %w", a.writeErr)
	}
	return a.exit(err)
}

func (a *app) track(err error) {
	if err != nil && a.writeErr == nil {
		a.writeErr = err
	}
}

func (a *app) printf(format string, args ...any) {
	_, err := fmt.Fprintf(a.p.Stdout, format, args...)
	a.track(err)
}

func (a *app) println(args ...any) {
	_, err := fmt.Fprintln(a.p.Stdout, args...)
	a.track(err)
}

func (a *app) print(args ...any) {
	_, err := fmt.Fprint(a.p.Stdout, args...)
	a.track(err)
}

func (a *app) write(b []byte) {
	_, err := a.p.Stdout.Write(b)
	a.track(err)
}

func (a *app) eprintf(format string, args ...any) {
	_, err := fmt.Fprintf(a.p.Stderr, format, args...)
	a.track(err)
}

func (a *app) eprintln(args ...any) {
	_, err := fmt.Fprintln(a.p.Stderr, args...)
	a.track(err)
}

func (a *app) eprint(args ...any) {
	_, err := fmt.Fprint(a.p.Stderr, args...)
	a.track(err)
}

func (a *app) exit(err error) int {
	var ue *usageError
	switch {
	case err == nil, errors.Is(err, errHelp):
		return 0
	case errors.Is(err, errReported):
		return 1
	case errors.As(err, &ue):
		if ue.msg != "" {
			a.eprintf("%s: %s\n", a.prog.name, ue.msg)
		}
		a.eprintf("Run \"%[1]s -h\" for the commands and \"%[1]s <command> -h\" for a command's flags.\n", a.prog.name)
		return 2
	default:
		a.eprintf("%s: %v\n", a.prog.name, err)
		a.emitFailure(err)
		return 1
	}
}

// trackedWriter is stdout, noting whether anything has been written to it.
type trackedWriter struct {
	w     io.Writer
	wrote bool
}

func (t *trackedWriter) Write(b []byte) (int, error) {
	t.wrote = t.wrote || len(b) > 0
	return t.w.Write(b)
}

// failure is why a command failed, as -json prints it. When the API answered
// with an error it is that error: its message, code and details, and the HTTP
// status. Otherwise there is only a message, the one stderr says.
type failure struct {
	Message string        `json:"message"`
	Code    string        `json:"code,omitempty"`
	Status  int           `json:"status,omitempty"`
	Details []ErrorDetail `json:"details,omitempty"`
}

// emitFailure tells a script why a command failed, on stdout, where it reads the
// answer. A command that has printed something has given its answer, and stdout
// stays one JSON document.
func (a *app) emitFailure(err error) {
	if !a.asJSON || a.stdout.wrote {
		return
	}
	f := failure{Message: err.Error()}
	var ae *APIError
	if errors.As(err, &ae) {
		f = failure{Message: ae.Message, Code: ae.Code, Status: ae.Status, Details: ae.Details}
	}
	// The exit status already says that it failed, so an object that cannot be
	// written changes nothing.
	_ = a.emit(map[string]failure{"error": f})
}

// flags makes a flag set that reports to stderr and never exits the process.
// synopsis is the command line it is run with, like "gembo positions show ID".
// The first flag set, named as the program, is the root: its help is the whole
// usage text.
func (a *app) flags(name, synopsis, description string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.p.Stderr)
	fs.Usage = func() {
		if name == a.prog.name {
			a.eprint(a.prog.usage)
		} else {
			a.eprintf("Usage: %s\n\n%s\n", synopsis, strings.TrimRight(description, "\n"))
		}
		a.eprintln("\nFlags:")
		fs.PrintDefaults()
	}
	return fs
}

// parse reads a flag set. The flag package has already said what was wrong, so
// a wrong flag is a usage error with nothing more to print.
func (a *app) parse(fs *flag.FlagSet, args []string) ([]string, error) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, errHelp
		}
		return nil, &usageError{}
	}
	return fs.Args(), nil
}

// parseAnywhere is parse for a command whose flags may follow its arguments, as
// in "positions add-margin ID -leg long AMOUNT".
func (a *app) parseAnywhere(fs *flag.FlagSet, args []string) ([]string, error) {
	var arguments []string
	for {
		rest, err := a.parse(fs, args)
		if err != nil || len(rest) == 0 {
			return arguments, err
		}
		arguments = append(arguments, rest[0])
		args = rest[1:]
	}
}

func (a *app) dispatch(ctx context.Context, args []string) error {
	cmd, rest := args[0], args[1:]
	do, ok := a.prog.commands[cmd]
	if !ok {
		return usagef("unknown command %q", cmd)
	}
	return do(a, ctx, rest)
}

// api returns the client, signed in. It is made on first use, so that a command
// that fails on its flags asks nothing of the API. A run that has no session, or
// only one that says it ended, stops here: nothing is sent to find out.
func (a *app) api() (*apiClient, error) {
	if a.client != nil {
		return a.client, nil
	}
	t, err := a.chooseAPI()
	if err != nil {
		return nil, err
	}
	s, ok, err := a.storedSession(t.base)
	if err != nil {
		return nil, err
	}
	switch {
	case !ok:
		return nil, a.notSignedIn()
	case s.expired(a.now()):
		return nil, a.sessionEnded(s)
	}
	c := a.newClient(t.base)
	c.token = s.Token
	a.client = c
	return c, nil
}

// get, post and the like keep each command to its own meaning.
func (a *app) call(ctx context.Context, method, path string, query url.Values, in any) (json.RawMessage, error) {
	c, err := a.api()
	if err != nil {
		return nil, err
	}
	raw, err := c.call(ctx, method, path, query, in)
	return raw, a.withSignInHint(err)
}

// callAt is call with the API's time of its reply.
func (a *app) callAt(ctx context.Context, method, path string, query url.Values, in any) (json.RawMessage, time.Time, error) {
	r, err := a.callReply(ctx, method, path, query, in)
	return r.data, r.at, err
}

// callReply is callAt with the cursor of the next page too, for a route that is
// read by pages.
func (a *app) callReply(ctx context.Context, method, path string, query url.Values, in any) (apiReply, error) {
	c, err := a.api()
	if err != nil {
		return apiReply{}, err
	}
	r, err := c.callReply(ctx, method, path, query, in)
	return r, a.withSignInHint(err)
}

// emit prints data as JSON, for -json.
func (a *app) emit(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode output: %w", err)
	}
	pretty, err := indentJSON(raw)
	if err != nil {
		return fmt.Errorf("encode output: %w", err)
	}
	_, err = a.p.Stdout.Write(pretty)
	return err
}

// confirm asks a yes or no question on stderr, so that stdout holds only the
// answer. Anything but yes, an empty answer and a closed stdin included, is a no.
func (a *app) confirm(question string) error {
	a.eprintf("%s [y/N] ", question)
	line, _ := a.stdin.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	if !strings.HasSuffix(line, "\n") {
		a.eprintln()
	}
	return errAborted
}

// needYesForJSON refuses a question that -json has no room for.
func (a *app) needYesForJSON(yes bool) error {
	if a.asJSON && !yes {
		return usagef("-json prints no questions: add -yes to go ahead")
	}
	return nil
}
