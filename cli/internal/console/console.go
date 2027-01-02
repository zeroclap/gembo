// Package console is what the two command lines share that needs the real
// process: signals, the standard streams and reading a password at a terminal.
// It is apart from internal/gembocli so that the logic links no terminal library
// and its tests need no terminal.
package console

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"

	"github.com/zeroclap/gembo/cli/internal/gembocli"
)

// Main runs one of the command lines on this process and exits with its status.
func Main(run func(context.Context, []string, gembocli.Process) int) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	p := gembocli.Process{
		Stdin:            os.Stdin,
		Stdout:           os.Stdout,
		Stderr:           os.Stderr,
		Getenv:           os.Getenv,
		UserConfigDir:    os.UserConfigDir,
		StdoutIsTerminal: term.IsTerminal(int(os.Stdout.Fd())),
	}
	// A password can be typed only at a terminal.
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		p.ReadPassword = func() (string, error) { return readPassword(ctx, fd) }
	}
	code := run(ctx, os.Args[1:], p)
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
