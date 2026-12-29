// private-integration runs each venue's private integration tests in the private
// CI job, whose address the test accounts' keys are bound to (issue #73). It
// SENDS REAL ORDERS on those accounts. See internal/privatelive/README.md.
//
// With -extract it instead reads a run's log on standard input and writes the
// replies recorded in it into the source tree.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/egressip"
	"github.com/zeroclap/gembo/internal/privatelive"
)

// testTimeout is each venue's, above the checks' own deadline and cleanup, so
// that the test is never killed while it holds a position.
const testTimeout = "20m"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// run returns the exit code: 0 when every venue passed, 1 when one did not, 2
// for a bad command line.
func run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("private-integration", flag.ContinueOnError)
	fs.SetOutput(errOut)
	list := fs.String("exchanges", strings.Join(ciaccounts.Venues, ","), "comma-separated venues to test")
	expectIP := fs.String("expect-ip", "", "public IP the requests must leave from; without the flag it is not checked")
	ipURL := fs.String("ip-url", egressip.DefaultURL, "URL that answers with the caller's public IP as plain text")
	ipWait := fs.Duration("ip-wait", egressip.DefaultWait, "how long to keep asking for the -expect-ip address")
	binDir := fs.String("bin-dir", "/usr/local/bin", "directory of the compiled tests, <venue>.test")
	extract := fs.String("extract", "", "write the recordings of the log on standard input under this backend directory, and run nothing")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	complain := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(errOut, "private-integration: "+format+"\n", a...)
		return 2
	}
	if fs.NArg() > 0 {
		return complain("unexpected argument %q", fs.Arg(0))
	}

	if *extract != "" {
		n, err := privatelive.Extract(in, *extract)
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "private-integration: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(out, "%d recordings written\n", n)
		return 0
	}

	var venues []string
	for _, v := range strings.Split(*list, ",") {
		v = strings.TrimSpace(v)
		if !ciaccounts.Known(v) {
			return complain("unknown venue %q in -exchanges", v)
		}
		venues = append(venues, v)
	}
	venues, err := ciaccounts.Narrow(venues, os.Getenv(ciaccounts.OnlyEnv))
	if err != nil {
		return complain("%v", err)
	}

	// An empty value must not switch the check off: it is what a job sends when
	// the address it was meant to carry is missing.
	checkIP := false
	fs.Visit(func(f *flag.Flag) { checkIP = checkIP || f.Name == "expect-ip" })
	if checkIP {
		want, err := egressip.Parse(*expectIP)
		if err != nil {
			return complain("%v", err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, *ipWait)
		defer cancel()
		if err := egressip.Wait(waitCtx, egressip.Check{
			URL: *ipURL, Want: want, Attempt: egressip.DefaultAttempt, Pause: egressip.DefaultPause,
		}); err != nil {
			_, _ = fmt.Fprintln(out, "egress_ip fail")
			return 1 // no key is used from an address nobody expects
		}
		_, _ = fmt.Fprintln(out, "egress_ip ok")
	}

	// One venue at a time, and every venue, whatever the one before did.
	passed := true
	verdicts := make([]string, 0, len(venues))
	for _, v := range venues {
		var seen bytes.Buffer
		cmd := exec.CommandContext(ctx, filepath.Join(*binDir, v+".test"),
			"-test.v", "-test.run=^TestPrivateIntegration$", "-test.timeout="+testTimeout)
		w := io.MultiWriter(out, &seen)
		cmd.Stdout, cmd.Stderr = w, w
		err := cmd.Run()
		if err != nil {
			// A test that could not start has printed nothing to say why.
			_, _ = fmt.Fprintf(out, "%s: %v\n", v, err)
		}
		// A binary that ran no test exits 0, so the last check must be seen too.
		verdict := "pass"
		if err != nil || !strings.Contains(seen.String(), "result "+v+" flat_at_end pass") {
			verdict, passed = "fail", false
		}
		verdicts = append(verdicts, v+" "+verdict)
	}
	for _, line := range verdicts {
		_, _ = fmt.Fprintln(out, line)
	}
	if !passed {
		_, _ = fmt.Fprintln(out, "FAIL")
		return 1
	}
	_, _ = fmt.Fprintln(out, "PASS")
	return 0
}
