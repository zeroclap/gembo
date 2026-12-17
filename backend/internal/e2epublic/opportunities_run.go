package e2epublic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// GatherOpportunities observes the API for the spec's window and then reads both
// opportunity lists whole. It only gathers; EvaluateOpportunities judges.
//
// Each poll reads the required symbols' rows of both kinds, which are few, and
// judges them as they come, so that a row that is wrong for one recompute and
// right in the next is still found. The lists are read whole once, at the end,
// by pages: that is where every pair is looked for and every row checked, those
// of other symbols too.
//
// alive, if non-nil, is polled every cycle; when it reports an error (a process
// under test died) gathering stops early and the error is recorded.
func GatherOpportunities(ctx context.Context, spec OpportunitySpec, api *APIClient, alive func() error) OpportunityData {
	var d OpportunityData
	started := time.Now()

	apiError := func(err error) {
		if ctx.Err() == nil {
			d.Extra = append(d.Extra, violation(AreaStack, "", KindAPIError, "%v", err))
		}
	}
	exited := func() bool {
		if alive == nil {
			return false
		}
		err := alive()
		if err != nil {
			d.Extra = append(d.Extra, violation(AreaStack, "", KindProcessExited, "%v", err))
		}
		return err != nil
	}

	// The newest quote each side of each row has been seen with.
	type side struct {
		kind                   domain.ArbitrageType
		symbol, pair, exchange string
	}
	seenQuote := map[side]time.Time{}
	// observeQuotes takes one reading of how far behind the collector a row read
	// at readAt was, and counts the quotes that are newer than the row had before.
	observeQuotes := func(op domain.Arbitrage, readAt time.Time) {
		quotes := quoteTimesOf(op)
		if len(quotes) == 0 {
			return
		}
		oldest := quotes[0].times.ReceivedAt
		for _, q := range quotes {
			if q.times.ReceivedAt.Before(oldest) {
				oldest = q.times.ReceivedAt
			}
			k := side{op.Type, op.Symbol, op.ExchangeA + "|" + op.ExchangeB, q.exchange}
			if prev, seen := seenQuote[k]; seen && q.times.ReceivedAt.After(prev) {
				d.QuoteChanges++
			}
			if prev := seenQuote[k]; q.times.ReceivedAt.After(prev) {
				seenQuote[k] = q.times.ReceivedAt
			}
		}
		if !oldest.IsZero() {
			d.QuoteLags = append(d.QuoteLags, readAt.Sub(oldest))
		}
	}

	deadline := started.Add(spec.Window)
	tick := time.NewTicker(spec.PollInterval)
	defer tick.Stop()
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return d
		case <-tick.C:
		}
		if exited() {
			return d
		}
		d.Polls++
		for _, sym := range spec.Symbols {
			for _, kind := range opportunityKinds {
				rows, err := api.Opportunities(ctx, kind, sym)
				readAt := time.Now()
				if err != nil {
					apiError(err)
					continue
				}
				for _, op := range rows {
					observeQuotes(op, readAt)
					for _, v := range CheckOpportunity(op) {
						d.Faults = append(d.Faults, OpportunityFault{Kind: op.Type, Violation: v})
					}
				}
			}
		}
	}
	if exited() || ctx.Err() != nil {
		return d
	}

	for _, kind := range opportunityKinds {
		rows, err := api.Opportunities(ctx, kind, "")
		if err != nil {
			d.ListErr = fmt.Sprintf("%s list: %v", kind, err)
			apiError(fmt.Errorf("read the %s opportunities: %w", kind, err))
			continue
		}
		d.Rows = append(d.Rows, rows...)
	}
	return d
}

// OpportunityRunConfig is a complete run of several venues: what to require and
// what to start.
type OpportunityRunConfig struct {
	Spec   OpportunitySpec
	Stack  StackConfig // Exchange, Exchanges, Worker and Policy are set by the run
	Commit string      // build identity, printed in the evidence
	Out    io.Writer   // progress lines; nil discards
}

// RunOpportunities starts the stack with every venue of the spec and the worker,
// observes the opportunities for the spec's window, and judges them.
//
// As for Run, the returned error is for harness failures: the run could not be
// carried out. A run that was carried out and found the data wanting, including
// a process that crashed, returns a failing report and a nil error.
func RunOpportunities(ctx context.Context, rc OpportunityRunConfig) (OpportunityReport, error) {
	if err := rc.Spec.Validate(); err != nil {
		return OpportunityReport{}, err
	}
	out := rc.Out
	if out == nil {
		out = io.Discard
	}
	rc.Stack.Exchange, rc.Stack.Exchanges = "", rc.Spec.Exchanges
	rc.Stack.Policy = rc.Spec.Policy()
	rc.Stack.Worker = true
	if rc.Spec.MaxQuoteLag > 0 && rc.Stack.Mode == ModeReplay {
		// A replay that does not change a quote cannot show how long a change takes.
		rc.Stack.Drift = rc.Spec.Symbols
	}

	progress := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }

	progress("starting redis, market-data-collector (%s), arbitrage-worker and api for %s",
		rc.Stack.Mode, strings.Join(rc.Spec.Exchanges, ", "))
	started := time.Now()
	stack, err := StartStack(ctx, rc.Stack)
	if err != nil {
		var exit *ProcessExitError
		if errors.As(err, &exit) {
			// A product process died while starting: a finding, with its log.
			rep := EvaluateOpportunities(rc.Spec, OpportunityData{
				Extra: []Violation{violation(AreaStack, "", KindProcessExited, "%v", exit)},
			})
			rep.Mode, rep.Commit, rep.Elapsed, rep.LogTail = rc.Stack.Mode, rc.Commit, time.Since(started), exit.LogTail
			return rep, nil
		}
		return OpportunityReport{}, err
	}
	defer stack.Stop()

	progress("stack is up after %s; observing the opportunities for %s",
		time.Since(started).Round(100*time.Millisecond), rc.Spec.Window)
	data := GatherOpportunities(ctx, rc.Spec, NewAPIClient(stack.APIURL, stack.Token), stack.Alive)
	if err := ctx.Err(); err != nil {
		return OpportunityReport{}, fmt.Errorf("e2e run interrupted: %w", err)
	}

	rep := EvaluateOpportunities(rc.Spec, data)
	rep.Mode, rep.Commit, rep.Elapsed = rc.Stack.Mode, rc.Commit, time.Since(started)
	if !rep.Passed() {
		rep.LogTail = stack.LogTail(25)
	}
	return rep, nil
}
