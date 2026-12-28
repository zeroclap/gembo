package e2epublic

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const (
	// EvidenceHeader opens the evidence block and EvidenceEndFormat closes it.
	// The closing line carries the number of non-blank lines the block holds
	// (header included, the closing line itself not), so a reader of a log
	// that may have lost lines can tell a whole block from a partial one:
	// .github/scripts/check-e2e-evidence.sh does, for the live job. Blank
	// lines are not counted because Cloud Logging does not keep them.
	EvidenceHeader    = "=== e2e-public evidence ==="
	EvidenceEndFormat = "=== end of e2e-public evidence: %d lines ==="
)

// logTailPrefix marks a process log line inside the evidence block.
const logTailPrefix = "  | "

// WriteSummary prints the short evidence summary: one block per check area,
// then the verdict and, on failure, every violation with its count, then the
// closing line that gives the block's length (EvidenceEndFormat).
func (r Report) WriteSummary(w io.Writer) { writeEvidenceBlock(w, r.writeBlock) }

// writeEvidenceBlock prints the block that write makes and, after it, the line
// that says how many non-blank lines the block holds (EvidenceEndFormat).
func writeEvidenceBlock(w io.Writer, write func(io.Writer)) {
	var block bytes.Buffer
	write(&block)
	lines := 0
	for _, l := range strings.Split(block.String(), "\n") {
		if strings.TrimSpace(l) != "" {
			lines++
		}
	}
	_, _ = w.Write(block.Bytes())
	_, _ = fmt.Fprintf(w, EvidenceEndFormat+"\n", lines)
}

func (r Report) writeBlock(w io.Writer) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	ok := func(b bool) string {
		if b {
			return "ok  "
		}
		return "FAIL"
	}
	ms := func(d time.Duration) string { return fmt.Sprintf("%dms", d.Milliseconds()) }

	p("%s", EvidenceHeader)
	p("exchange=%s mode=%s commit=%s window=%s elapsed=%s polls=%d",
		r.Spec.Exchange, r.Mode, orUnknown(r.Commit), r.Spec.Window, r.Elapsed.Round(time.Second), r.Polls)
	p("required=%s min_tickers=%d max_ticker_age=%s max_funding_age=%s",
		strings.Join(r.Spec.Symbols, ","), r.Spec.MinTickers, r.Spec.MaxTickerAge, r.Spec.MaxFundingAge)

	p("")
	p("markets")
	for _, m := range r.Markets {
		if m.Market == nil {
			p("  %s %-15s missing", ok(m.OK), m.Symbol)
			continue
		}
		p("  %s %-15s type=%s active=%v status=%s(%s) contract_size=%s amount_step=%s taker_fee=%s maker_fee=%s",
			ok(m.OK), m.Symbol, m.Market.MarketType, m.Market.Active, m.Market.TradingStatus, m.Market.NativeStatus, m.Market.ContractSize, m.Market.AmountStep, m.Market.TakerFee, m.Market.MakerFee)
	}

	p("tickers (distinct valid observations per symbol; age = exchange timestamp to API read)")
	for _, t := range r.Tickers {
		p("  %s %-15s valid=%d (min %d) invalid=%d polls=%d missing=%d age p50=%s p95=%s max=%s | exchange->collector lag p50=%s p95=%s max=%s",
			ok(t.OK), t.Symbol, t.Valid, r.Spec.MinTickers, t.Invalid, t.Polls, t.Missing,
			ms(t.AgeAtAPI.P50), ms(t.AgeAtAPI.P95), ms(t.AgeAtAPI.Max),
			ms(t.RecvLag.P50), ms(t.RecvLag.P95), ms(t.RecvLag.Max))
		if t.Last != nil {
			change := "none"
			if t.Last.Change24h.Valid {
				change = t.Last.Change24h.Decimal.Round(3).String() + "%"
			}
			p("       last bid=%s x %s ask=%s x %s change_24h=%s source_time=%s",
				t.Last.Bid, sizeOrNone(t.Last.BidQty), t.Last.Ask, sizeOrNone(t.Last.AskQty), change, t.Last.SourceTime.Format(time.RFC3339Nano))
		}
	}

	p("funding")
	for _, f := range r.Funding {
		if f.Last == nil {
			p("  %s %-15s missing (polls=%d missing=%d)", ok(f.OK), f.Symbol, f.Polls, f.Missing)
			continue
		}
		fr := f.Last.View.FundingRate
		until := "n/a"
		if !fr.NextFundingTime.IsZero() {
			until = fr.NextFundingTime.Sub(f.Last.At).Round(time.Minute).String()
		}
		interval := "unknown"
		if fr.IntervalHours > 0 {
			interval = fmt.Sprintf("%dh", fr.IntervalHours)
		}
		p("  %s %-15s rate=%s interval=%s next_funding_in=%s polls=%d invalid=%d",
			ok(f.OK), f.Symbol, fr.Rate, interval, until, f.Polls, f.Invalid)
	}

	p("funding history (settlements of the last %s of each symbol, at most %s apart)", historyWindow, settlementGapOf(r.Spec.Exchange))
	if len(r.History) == 0 {
		p("  not read for this venue")
	}
	for _, h := range r.History {
		if h.Symbol == "" {
			p("  %s every contract  settlements=%d contracts=%d over %s", ok(h.OK), h.Settlements, h.Contracts, allHistoryWindow)
			continue
		}
		if h.Settlements == 0 {
			p("  %s %-15s no settlements", ok(h.OK), h.Symbol)
			continue
		}
		p("  %s %-15s settlements=%d first=%s last=%s paid=%s%%", ok(h.OK), h.Symbol, h.Settlements,
			h.First.Format(time.RFC3339), h.Last.Format(time.RFC3339), h.Paid.Shift(2).Round(4))
	}

	p("funding history stored by the collector (waited %s)", r.HistoryWaited.Round(time.Second))
	if len(r.Stored) == 0 {
		p("  not read for this venue")
	}
	if s := r.HistoryStatus; s != nil && s.Reported {
		p("  health: tracked=%d complete=%d pending=%d errors=%d", s.Tracked, s.Complete, s.Pending, s.Errors)
	}
	for _, s := range r.Stored {
		if s.Through.IsZero() {
			p("  %s %-15s nothing stored", ok(s.OK), s.Symbol)
			continue
		}
		p("  %s %-15s settlements=%d from=%s through=%s", ok(s.OK), s.Symbol, s.Settlements,
			s.From.Format(time.RFC3339), s.Through.Format(time.RFC3339))
	}

	p("readback (API value equals the value the collector stored)")
	if len(r.Readback) == 0 {
		p("  none performed")
	}
	for _, rb := range r.Readback {
		state := "equal"
		switch {
		case rb.Err != "":
			state = "unavailable: " + rb.Err
		case !rb.Equal:
			state = fmt.Sprintf("DIFFERS: %v", rb.Diff)
		}
		p("  %s %-8s %-15s attempts=%d %s", ok(rb.Err == "" && rb.Equal), rb.Kind, rb.Symbol, rb.Attempts, state)
	}

	p("exchange totals (evidence only)")
	if r.TotalsErr != "" {
		p("  unavailable: %s", r.TotalsErr)
	} else {
		t := r.Totals
		p("  markets=%d tickers=%d (valid=%d stale=%d invalid=%d) funding=%d (known=%d unknown_interval=%d half_known=%d)",
			t.Markets, t.Tickers, t.TickersValid, t.TickersStale, t.TickersInvalid,
			t.Funding, t.FundingKnown, t.FundingUnknown, t.FundingHalfKnown)
		if d := distOf(t.TickerAges); d.N > 0 {
			p("  ticker age at that reading (%d valid or stale) p50=%s p90=%s p95=%s p99=%s max=%s",
				d.N, ms(d.P50), ms(d.P90), ms(d.P95), ms(d.P99), ms(d.Max))
		}
		if len(t.TickerFaults) > 0 {
			var faults []string
			for _, kind := range slices.Sorted(maps.Keys(t.TickerFaults)) {
				faults = append(faults, fmt.Sprintf("%s=%d", kind, t.TickerFaults[kind]))
			}
			p("  invalid tickers by fault: %s", strings.Join(faults, " "))
		}
		if t.FundingUnknown > 0 {
			examples := ""
			if len(t.UnknownActiveSymbols) > 0 {
				examples = ", e.g. " + strings.Join(t.UnknownActiveSymbols, ",")
			}
			p("  unknown_interval by market: active_perpetual=%d%s dated_or_inactive=%d unlisted=%d",
				t.FundingUnknownActive, examples,
				t.FundingUnknown-t.FundingUnknownActive-t.FundingUnknownUnlisted, t.FundingUnknownUnlisted)
		}
	}

	writeVerdict(w, r.Violations, r.Mode, r.LogTail)
}

// writeVerdict prints the result and, on failure, each violation with its count,
// a hint for a live run, and the end of the process logs.
func writeVerdict(w io.Writer, violations []Violation, mode, logTail string) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	p("")
	if len(violations) == 0 {
		p("RESULT: PASS")
		return
	}
	p("RESULT: FAIL (%d distinct violations)", len(violations))
	for _, v := range violations {
		scope := v.Area
		if v.Symbol != "" {
			scope += " " + v.Symbol
		}
		p("  - [%s] %s x%d: %s", scope, v.Kind, max(v.Count, 1), v.Detail)
	}
	if mode == ModeLive {
		p("hint: live mode needs non-US egress (Bybit and Binance block US IPs); check with `exchange-probe -print-egress`")
	}
	if logTail != "" {
		p("")
		p("process logs:")
		// The processes log JSON. Cloud Logging stores a bare JSON line as a
		// structured payload, which the live job's text read would not return,
		// so every line is marked as text.
		for _, line := range strings.Split(strings.TrimRight(logTail, "\n"), "\n") {
			p("%s%s", logTailPrefix, line)
		}
	}
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func sizeOrNone(qty decimal.NullDecimal) string {
	if !qty.Valid {
		return "none"
	}
	return qty.Decimal.String()
}
