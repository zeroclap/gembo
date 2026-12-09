// Command gembo is the operator's command line for Gembo's API: positions, the
// order guard's halt and resume, and flatten. See README.md next to this file.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/zeroclap/gembo/internal/gembocli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := gembocli.Run(ctx, os.Args[1:], gembocli.Process{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Getenv: os.Getenv,
	})
	stop()
	os.Exit(code)
}
