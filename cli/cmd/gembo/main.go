// Command gembo is the operator's command line for Gembo's API: sign-in,
// exchange keys and balances, market data, opportunities, positions, the order
// guard's halt and resume, flatten, P&L, health, and named APIs.
// See README.md next to this file.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"

	"github.com/zeroclap/gembo/cli/internal/gembocli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	p := gembocli.Process{
		Stdin:         os.Stdin,
		Stdout:        os.Stdout,
		Stderr:        os.Stderr,
		Getenv:        os.Getenv,
		UserConfigDir: os.UserConfigDir,
		// Here and not in internal/gembocli, like the password prompt below.
		StdoutIsTerminal: term.IsTerminal(int(os.Stdout.Fd())),
	}
	// A password can be typed only at a terminal, and the terminal is the only
	// thing here that needs more than a reader, so it is wired here and not in
	// internal/gembocli.
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		p.ReadPassword = func() (string, error) { return readPassword(ctx, fd) }
	}
	code := gembocli.Run(ctx, os.Args[1:], p)
	stop()
	os.Exit(code)
}

// readPassword reads a line from the terminal with echo off. An interrupt is
// caught by the signal handler and not by the terminal, so without the select
// Ctrl-C would leave the prompt waiting with the echo still off.
func readPassword(ctx context.Context, fd int) (string, error) {
	state, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	type result struct {
		password []byte
		err      error
	}
	done := make(chan result, 1)
	go func() {
		password, err := term.ReadPassword(fd)
		done <- result{password, err}
	}()
	select {
	case r := <-done:
		return string(r.password), r.err
	case <-ctx.Done():
		_ = term.Restore(fd, state)
		return "", ctx.Err()
	}
}
