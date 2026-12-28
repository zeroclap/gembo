package e2epublic

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

// The funding history call (issue #168) is not behind the API yet, so the e2e
// makes it itself, on the adapter the collector is built with: the live one, or
// the replay of the recording.

const (
	// historyWindow is how far back each required symbol's settlements are read:
	// the week Gembo is to keep (issue #167).
	historyWindow = 7 * 24 * time.Hour
	// maxSettlementGap is the longest a required symbol goes without a
	// settlement: 8 h, the longest interval in use for them, and the time a
	// venue may take to publish one.
	maxSettlementGap = 8*time.Hour + 15*time.Minute
	// hourlySettlementGap is the same on a venue that settles every contract
	// every hour (Hyperliquid, issue #246): under 8 h, hours could be missing.
	hourlySettlementGap = time.Hour + 15*time.Minute

	// The call for every contract is read for a day that ended long enough ago
	// to be published in full, and compared with each symbol's own call.
	allHistoryWindow = 24 * time.Hour
	allHistoryDelay  = 15 * time.Minute
)

// HistoryObs is one call for funding settlements.
type HistoryObs struct {
	Since, Until time.Time
	Rows         []domain.FundingSettlement
	Err          string
}

// HistoryData is what the funding history calls of a run returned.
type HistoryData struct {
	Symbols map[string]HistoryObs // by required symbol
	All     *HistoryObs           // every contract at once; nil where the venue has no such call
}

// HistoryEvidence summarises one call.
type HistoryEvidence struct {
	Symbol      string // empty for the call for every contract
	Settlements int
	Contracts   int // contracts in the call for every contract
	First, Last time.Time
	Paid        decimal.Decimal // the rates added up
	OK          bool
}

// unavailable is a history that cannot be read, so that every call says why.
type unavailable struct{ err error }

func (u unavailable) FundingSettlements(context.Context, string, time.Time, time.Time) ([]domain.FundingSettlement, error) {
	return nil, u.err
}

// historyReader is the adapter whose history a run of cfg judges, nil for a
// venue whose history Gembo does not read.
func historyReader(cfg StackConfig) base.FundingHistoryReader {
	if !ccxtutil.HasFundingHistory(cfg.Exchange) {
		return nil
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var exchange base.Exchange
	if cfg.Mode == ModeReplay {
		client, err := replay.New(logger, cfg.Exchange, cfg.FixturesDir)
		if err != nil {
			return unavailable{err}
		}
		exchange = client.Adapter()
	} else {
		registry := exchanges.BuildPublicRegistry(&config.Config{
			Exchanges: []config.ExchangeCfg{{ID: cfg.Exchange, Enabled: true}},
		}, logger)
		ex, err := registry.Get(cfg.Exchange)
		if err != nil {
			return unavailable{err}
		}
		exchange = ex
	}
	reader, ok := exchange.(base.FundingHistoryReader)
	if !ok {
		// Evaluate then reports that nothing was read.
		return nil
	}
	return reader
}

// GatherHistory reads each required symbol's settlements and, where the venue
// has the call, those of every contract.
func GatherHistory(ctx context.Context, spec Spec, reader base.FundingHistoryReader) HistoryData {
	data := HistoryData{Symbols: map[string]HistoryObs{}}
	if reader == nil {
		return data
	}
	observe := func(since, until time.Time, call func() ([]domain.FundingSettlement, error)) HistoryObs {
		obs := HistoryObs{Since: since, Until: until}
		rows, err := call()
		if err != nil {
			obs.Err = err.Error()
		}
		obs.Rows = rows
		return obs
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, symbol := range spec.Symbols {
		since := now.Add(-historyWindow)
		data.Symbols[symbol] = observe(since, now, func() ([]domain.FundingSettlement, error) {
			return reader.FundingSettlements(ctx, symbol, since, now)
		})
	}
	if all, ok := reader.(base.AllFundingHistoryReader); ok {
		until := now.Add(-allHistoryDelay)
		since := until.Add(-allHistoryWindow)
		obs := observe(since, until, func() ([]domain.FundingSettlement, error) {
			return all.AllFundingSettlements(ctx, since, until)
		})
		data.All = &obs
	}
	return data
}

// settlementGapOf is the longest a required symbol goes without a settlement on
// a venue.
func settlementGapOf(exchange string) time.Duration {
	if exchange == "hyperliquid" {
		return hourlySettlementGap
	}
	return maxSettlementGap
}

// CheckHistory judges a required symbol's settlements: of this venue and symbol,
// at whole seconds inside the window, oldest first and one per time, rates
// within the sanity bound, and the window covered without a gap.
func CheckHistory(spec Spec, symbol string, o HistoryObs) []Violation {
	var vs []Violation
	add := func(kind, format string, args ...any) {
		vs = append(vs, violation(AreaHistory, symbol, kind, format, args...))
	}
	if o.Err != "" {
		add(KindHistoryError, "%s", o.Err)
		return vs
	}
	if len(o.Rows) == 0 {
		add(KindHistoryMissing, "no settlements from %s to %s", o.Since.Format(time.RFC3339), o.Until.Format(time.RFC3339))
		return vs
	}
	previous, gap := o.Since, settlementGapOf(spec.Exchange)
	for i, s := range o.Rows {
		at := s.SettledAt.Format(time.RFC3339Nano)
		if s.ExchangeID != spec.Exchange || s.Symbol != symbol {
			add(KindIdentity, "a settlement at %s is of %s %s", at, s.ExchangeID, s.Symbol)
		}
		if s.SettledAt.Nanosecond() != 0 || s.SettledAt.Before(o.Since) || s.SettledAt.After(o.Until) {
			add(KindHistoryWindow, "%s is not a whole second from %s to %s", at, o.Since.Format(time.RFC3339), o.Until.Format(time.RFC3339))
		}
		if i > 0 && !s.SettledAt.After(o.Rows[i-1].SettledAt) {
			add(KindHistoryOrder, "%s does not follow %s", at, o.Rows[i-1].SettledAt.Format(time.RFC3339))
		}
		if s.Rate.Abs().GreaterThan(decimal.NewFromFloat(fundingRateBound)) {
			add(KindRateOutOfBounds, "rate %s at %s exceeds %v", s.Rate, at, fundingRateBound)
		}
		if s.SettledAt.Sub(previous) > gap {
			add(KindHistoryGap, "no settlement from %s to %s", previous.Format(time.RFC3339), at)
		}
		previous = s.SettledAt
	}
	if o.Until.Sub(previous) > gap {
		add(KindHistoryGap, "no settlement from %s to %s", previous.Format(time.RFC3339), o.Until.Format(time.RFC3339))
	}
	return vs
}

// checkAllHistory judges the call for every contract: ordered by time and then
// symbol, one row per both, and the same settlements of each required symbol as
// that symbol's own call.
func checkAllHistory(spec Spec, all HistoryObs, symbols map[string]HistoryObs) []Violation {
	var vs []Violation
	add := func(symbol, kind, format string, args ...any) {
		vs = append(vs, violation(AreaHistory, symbol, kind, format, args...))
	}
	if all.Err != "" {
		add("", KindHistoryError, "every contract: %s", all.Err)
		return vs
	}
	for i := 1; i < len(all.Rows); i++ {
		a, b := all.Rows[i-1], all.Rows[i]
		if c := b.SettledAt.Compare(a.SettledAt); c < 0 || (c == 0 && b.Symbol <= a.Symbol) {
			add("", KindHistoryOrder, "every contract: %s %s does not follow %s %s",
				b.Symbol, b.SettledAt.Format(time.RFC3339), a.Symbol, a.SettledAt.Format(time.RFC3339))
		}
	}
	// of are the settlements of symbol within the window of the call for all.
	of := func(rows []domain.FundingSettlement, symbol string) []string {
		var out []string
		for _, s := range rows {
			if s.Symbol == symbol && !s.SettledAt.Before(all.Since) && !s.SettledAt.After(all.Until) {
				out = append(out, s.SettledAt.Format(time.RFC3339)+" "+s.Rate.String())
			}
		}
		return out
	}
	for _, symbol := range spec.Symbols {
		one, inAll := of(symbols[symbol].Rows, symbol), of(all.Rows, symbol)
		switch {
		case len(inAll) == 0:
			add(symbol, KindHistoryMissing, "the call for every contract has no settlement of %s", symbol)
		case !slices.Equal(one, inAll):
			add(symbol, KindHistoryDiffers, "the call for every contract gives %v, the symbol's own %v", inAll, one)
		}
	}
	return vs
}

// evaluateHistory judges the history of a venue whose history Gembo reads. It
// reports nothing about any other venue.
func evaluateHistory(spec Spec, d HistoryData) ([]HistoryEvidence, []Violation) {
	if !ccxtutil.HasFundingHistory(spec.Exchange) {
		return nil, nil
	}
	var (
		evidence []HistoryEvidence
		vs       []Violation
	)
	summarise := func(symbol string, o HistoryObs, ok bool) {
		e := HistoryEvidence{Symbol: symbol, Settlements: len(o.Rows), OK: ok}
		contracts := map[string]bool{}
		for _, s := range o.Rows {
			e.Paid = e.Paid.Add(s.Rate)
			contracts[s.Symbol] = true
		}
		if len(o.Rows) > 0 {
			e.First, e.Last = o.Rows[0].SettledAt, o.Rows[len(o.Rows)-1].SettledAt
		}
		if symbol == "" {
			e.Contracts = len(contracts)
		}
		evidence = append(evidence, e)
	}
	for _, symbol := range spec.Symbols {
		obs, read := d.Symbols[symbol]
		var found []Violation
		if read {
			found = CheckHistory(spec, symbol, obs)
		} else {
			found = []Violation{violation(AreaHistory, symbol, KindHistoryMissing, "no funding history was read for %s", symbol)}
		}
		summarise(symbol, obs, len(found) == 0)
		vs = append(vs, found...)
	}
	if d.All != nil {
		found := checkAllHistory(spec, *d.All, d.Symbols)
		summarise("", *d.All, len(found) == 0)
		vs = append(vs, found...)
	}
	return evidence, vs
}
