// Package gembocli is the operator's command line for Gembo's API (issue #71).
//
// It is a thin client: it signs in with the API's own authentication and calls
// its routes. It reads no database or Redis and reaches no venue, so every
// order it causes passes the API's checks and then position-manager's order
// guard. cmd/gembo is the entry point; its README lists the commands.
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

const (
	envAPIURL   = "GEMBO_API_URL"
	envToken    = "GEMBO_TOKEN"
	envEmail    = "GEMBO_EMAIL"
	envPassword = "GEMBO_PASSWORD"

	defaultAPIURL  = "http://localhost:8080"
	defaultTimeout = 30 * time.Second
)

const usageText = `gembo: the operator's command line for Gembo's API.

Usage:
  gembo [-api URL] [-json] [-timeout 30s] <command> [flags] [arguments]

Commands:
  positions preflight   check an open against both venues' limits; sends nothing
  positions open        preflight, ask, then create a position for position-manager to open
  positions list        list positions (-status, -symbol)
  positions show ID     one position and its orders
  positions close ID    ask position-manager to close a position
  positions wait ID     wait until a position is closed, or open (-for, -timeout)
  pnl show ID           one position's net P&L: price, funding and fees, per leg (-fills)
  pnl summary           net P&L by UTC day, venue and strategy (-from, -to)
  pnl recompute         compute the stored P&L again from the stored fills; asks no venue
  guard                the order guard: mode, kill switch, caps and what is in use
  halt                  set the kill switch: nothing that opens or increases exposure is sent
  resume                clear the kill switch
  flatten               ask for every open position to be closed (-wait to see it done)

-api, -json and -timeout go before the command; a command's own flags go before
its arguments: gembo -json positions list -status open

Sign-in is by environment variable, never by flag, so that no secret reaches a
shell history or a process list:
  GEMBO_API_URL     the API (default http://localhost:8080); plain http only to this machine
  GEMBO_TOKEN       a token, or
  GEMBO_EMAIL and GEMBO_PASSWORD, to sign in for this run

Exit status: 0 done, 1 failed or not confirmed, 2 wrong usage.
Run "gembo <command> -h" for the flags of a command.
`

// Process is what Run reads and writes, so that a test needs no process.
type Process struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Getenv func(string) string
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
	p      Process
	stdin  *bufio.Reader
	asJSON bool
	apiURL string

	timeout time.Duration
	client  *apiClient

	// writeErr is the first failure to write to stdout or stderr.
	writeErr error
}

// Run executes one command line and returns the exit status.
func Run(ctx context.Context, args []string, p Process) int {
	if p.Stdin == nil {
		p.Stdin = strings.NewReader("")
	}
	if p.Getenv == nil {
		p.Getenv = func(string) string { return "" }
	}
	a := &app{p: p, stdin: bufio.NewReader(p.Stdin)}

	fs := a.flags("gembo", "", "")
	fs.StringVar(&a.apiURL, "api", orDefault(p.Getenv(envAPIURL), defaultAPIURL), "the API's address")
	fs.BoolVar(&a.asJSON, "json", false, "print the API's data as JSON and nothing else; commands that ask first then need -yes")
	fs.DurationVar(&a.timeout, "timeout", defaultTimeout, "how long one request may take")
	rest, err := a.parse(fs, args)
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

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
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
			a.eprintf("gembo: %s\n", ue.msg)
		}
		a.eprintln(`Run "gembo -h" for the commands and "gembo <command> -h" for a command's flags.`)
		return 2
	default:
		a.eprintf("gembo: %v\n", err)
		return 1
	}
}

// flags makes a flag set that reports to stderr and never exits the process.
// synopsis is the command line it is run with, like "gembo positions show ID".
// The first flag set, "gembo", is the root: its help is the whole usage text.
func (a *app) flags(name, synopsis, description string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.p.Stderr)
	fs.Usage = func() {
		if name == "gembo" {
			a.eprint(usageText)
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

func (a *app) dispatch(ctx context.Context, args []string) error {
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "positions":
		return a.positions(ctx, rest)
	case "pnl":
		return a.pnl(ctx, rest)
	case "guard":
		return a.guard(ctx, rest)
	case "halt":
		return a.halt(ctx, rest)
	case "resume":
		return a.resume(ctx, rest)
	case "flatten":
		return a.flatten(ctx, rest)
	case "help":
		a.print(usageText)
		return nil
	}
	return usagef("unknown command %q", cmd)
}

// api returns the client, signed in. It is made on first use, so that a command
// that fails on its flags asks nothing of the API.
func (a *app) api(ctx context.Context) (*apiClient, error) {
	if a.client != nil {
		return a.client, nil
	}
	base, err := parseAPIURL(a.apiURL)
	if err != nil {
		return nil, err
	}
	c := newClient(base, a.timeout)
	if token := strings.TrimSpace(a.p.Getenv(envToken)); token != "" {
		c.token = token
	} else {
		email, password := strings.TrimSpace(a.p.Getenv(envEmail)), a.p.Getenv(envPassword)
		if email == "" || password == "" {
			return nil, fmt.Errorf("not signed in: set %s, or %s and %s", envToken, envEmail, envPassword)
		}
		if err := c.login(ctx, email, password); err != nil {
			return nil, err
		}
	}
	a.client = c
	return c, nil
}

// get, post and the like keep each command to its own meaning.
func (a *app) call(ctx context.Context, method, path string, query url.Values, in any) (json.RawMessage, error) {
	c, err := a.api(ctx)
	if err != nil {
		return nil, err
	}
	return c.call(ctx, method, path, query, in)
}

// callAt is call with the API's time of its reply.
func (a *app) callAt(ctx context.Context, method, path string, query url.Values, in any) (json.RawMessage, time.Time, error) {
	c, err := a.api(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	return c.callAt(ctx, method, path, query, in)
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
