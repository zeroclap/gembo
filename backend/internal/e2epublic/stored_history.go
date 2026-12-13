package e2epublic

// The funding history the collector stores (issue #169): that it covers the
// whole window for each required symbol, holds what the venue's own call
// returns, and is reported by the API's health.

import (
	"context"
	"slices"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

const (
	// How long the collector is given, after the observation window, to have
	// read the required symbols. Live, it reads every contract of the venue one
	// at a time within a budget, and they come in the order of their symbols.
	storedWaitLive   = 6 * time.Minute
	storedWaitReplay = 30 * time.Second
	storedPollEvery  = 500 * time.Millisecond

	// replayShift is how far apart two replays of one settlement may place it:
	// each process moves the recording to its own start.
	replayShift = 2 * time.Minute
)

// HistoryStatusView is a venue's row of the funding history in health.
type HistoryStatusView struct {
	domain.FundingHistoryStatus
	Reported bool `json:"reported"`
}

// StoredReader reads the funding history the collector stored.
type StoredReader interface {
	FundingCoverage(ctx context.Context, exchangeID string, symbols []string) (map[string]domain.FundingCoverage, error)
	FundingSettlements(ctx context.Context, exchangeID, symbol string, since, until time.Time) ([]domain.FundingSettlement, error)
}

// StoredObs is what was stored of one symbol.
type StoredObs struct {
	Coverage domain.FundingCoverage // zero if there is none
	Rows     []domain.FundingSettlement
}

// StoredHistory is what the collector had stored and reported.
type StoredHistory struct {
	Replay  bool
	Symbols map[string]StoredObs // by required symbol
	Status  *HistoryStatusView   // nil when health has no row for the venue
	Waited  time.Duration
	Err     string // why it could not be read
}

// StoredEvidence summarises what was stored of one symbol.
type StoredEvidence struct {
	Symbol        string
	Settlements   int
	From, Through time.Time
	OK            bool
}

// GatherStoredHistory waits for the collector to have read every required
// symbol, and in replay every contract, and returns what it stored. It gives up
// after wait, or when alive reports that a process has died.
func GatherStoredHistory(ctx context.Context, spec Spec, replay bool, api *APIClient, store StoredReader, wait time.Duration, alive func() error) StoredHistory {
	out := StoredHistory{Replay: replay, Symbols: map[string]StoredObs{}}
	if !ccxtutil.HasFundingHistory(spec.Exchange) {
		return out
	}
	start := time.Now()
	for {
		coverage, err := store.FundingCoverage(ctx, spec.Exchange, spec.Symbols)
		if err != nil {
			out.Err = err.Error()
			return out
		}
		status, err := api.FundingHistory(ctx, spec.Exchange)
		if err != nil {
			out.Err = err.Error()
			return out
		}
		out.Status, out.Waited = status, time.Since(start)
		for _, symbol := range spec.Symbols {
			out.Symbols[symbol] = StoredObs{Coverage: coverage[symbol]}
		}
		if settled(spec, replay, coverage, status) || time.Since(start) >= wait ||
			ctx.Err() != nil || (alive != nil && alive() != nil) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(storedPollEvery):
		}
	}
	for _, symbol := range spec.Symbols {
		obs := out.Symbols[symbol]
		rows, err := store.FundingSettlements(ctx, spec.Exchange, symbol, obs.Coverage.From, obs.Coverage.Through)
		if err != nil {
			out.Err = err.Error()
			return out
		}
		obs.Rows = rows
		out.Symbols[symbol] = obs
	}
	return out
}

// settled reports whether there is nothing more to wait for: the status is in,
// every required symbol has been tried, and in replay every contract has; or
// every contract has been tried, so a symbol with nothing never will have.
func settled(spec Spec, replay bool, coverage map[string]domain.FundingCoverage, status *HistoryStatusView) bool {
	if status == nil || !status.Reported || status.Tracked == 0 {
		return false
	}
	if status.Pending == 0 {
		return true
	}
	if replay {
		return false
	}
	for _, symbol := range spec.Symbols {
		c := coverage[symbol]
		if c.Through.IsZero() && c.LastError == "" {
			return false
		}
	}
	return true
}

// evaluateStored judges what the collector stored for a venue whose history
// Gembo reads. read is what the venue's own call returned to this run.
func evaluateStored(spec Spec, d StoredHistory, read HistoryData) ([]StoredEvidence, []Violation) {
	if !ccxtutil.HasFundingHistory(spec.Exchange) {
		return nil, nil
	}
	var (
		evidence []StoredEvidence
		vs       []Violation
	)
	add := func(symbol, kind, format string, args ...any) {
		vs = append(vs, violation(AreaHistory, symbol, kind, format, args...))
	}
	if d.Err != "" {
		add("", KindHistoryError, "stored history: %s", d.Err)
	}
	switch {
	case d.Status == nil:
		add("", KindHistoryStatus, "health has no funding history row for %s", spec.Exchange)
	case !d.Status.Reported:
		add("", KindHistoryStatus, "market-data-collector reported nothing for %s", spec.Exchange)
	case d.Replay && (d.Status.Tracked == 0 || d.Status.Complete != d.Status.Tracked):
		add("", KindHistoryStatus, "%d of %d contracts complete (%d pending, %d errors) after %s",
			d.Status.Complete, d.Status.Tracked, d.Status.Pending, d.Status.Errors, d.Waited.Round(time.Second))
	}
	for _, symbol := range spec.Symbols {
		obs := d.Symbols[symbol]
		c := obs.Coverage
		before := len(vs)
		switch {
		case c.Through.IsZero():
			add(symbol, KindHistoryNotStored, "no history stored after %s: %s", d.Waited.Round(time.Second), c.LastError)
		case c.LastError != "":
			add(symbol, KindHistoryError, "the collector's last read failed: %s", c.LastError)
		case c.From.After(c.Through.Add(-historyWindow)):
			add(symbol, KindHistoryWindow, "stored from %s through %s, less than %s",
				c.From.Format(time.RFC3339), c.Through.Format(time.RFC3339), historyWindow)
		default:
			since := c.Through.Add(-historyWindow)
			window := HistoryObs{Since: since, Until: c.Through, Rows: slices.DeleteFunc(slices.Clone(obs.Rows),
				func(s domain.FundingSettlement) bool { return s.SettledAt.Before(since) })}
			vs = append(vs, CheckHistory(spec, symbol, window)...)
			compareStored(spec, d.Replay, c, obs.Rows, read.Symbols[symbol].Rows, add)
		}
		evidence = append(evidence, StoredEvidence{
			Symbol: symbol, Settlements: len(obs.Rows), From: c.From, Through: c.Through, OK: len(vs) == before,
		})
	}
	return evidence, vs
}

// compareStored requires every settlement the venue returned to this run, up to
// where the store's coverage ends, to be stored with the same rate.
func compareStored(spec Spec, replay bool, c domain.FundingCoverage, stored, read []domain.FundingSettlement,
	add func(symbol, kind, format string, args ...any),
) {
	var apart time.Duration
	if replay {
		apart = replayShift
	}
	for _, r := range read {
		if r.SettledAt.After(c.Through.Add(-apart)) || r.SettledAt.Before(c.From.Add(apart)) {
			continue
		}
		if !slices.ContainsFunc(stored, func(s domain.FundingSettlement) bool {
			return s.SettledAt.Sub(r.SettledAt).Abs() <= apart && s.Rate.Equal(r.Rate)
		}) {
			add(r.Symbol, KindHistoryDiffers, "the venue's %s at %s is not stored", r.Rate, r.SettledAt.Format(time.RFC3339))
			return
		}
	}
}
