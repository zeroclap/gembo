package e2epublic

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// WriteSummary prints the evidence of a run of several venues in the same block
// as a run of one (EvidenceHeader to EvidenceEndFormat), so that what reads one
// reads the other.
func (r OpportunityReport) WriteSummary(w io.Writer) { writeEvidenceBlock(w, r.writeBlock) }

func (r OpportunityReport) writeBlock(w io.Writer) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }

	p("%s", EvidenceHeader)
	p("opportunities exchanges=%s mode=%s commit=%s window=%s elapsed=%s polls=%d rows=%d",
		strings.Join(r.Spec.Exchanges, ","), r.Mode, orUnknown(r.Commit), r.Spec.Window,
		r.Elapsed.Round(time.Second), r.Polls, r.Rows)
	p("required=%s max_ticker_age=%s max_funding_age=%s",
		strings.Join(r.Spec.Symbols, ","), r.Spec.MaxTickerAge, r.Spec.MaxFundingAge)

	p("")
	p("opportunities (a row for every pair of the exchanges, each checked against its own quotes)")
	if len(r.Evidence) == 0 {
		p("  none read")
	}
	for _, ev := range r.Evidence {
		ok := "ok  "
		if !ev.OK {
			ok = "FAIL"
		}
		rt := "n/a"
		if ev.MinRT.Valid && ev.MaxRT.Valid {
			rt = fmt.Sprintf("%s%% to %s%%", roundedPct(ev.MinRT.Decimal), roundedPct(ev.MaxRT.Decimal))
		}
		p("  %s %-15s %-8s pairs=%d/%d book_round_trip=%s", ok, ev.Symbol, ev.Kind, ev.Served, ev.Expected, rt)
	}

	if r.Spec.MaxQuoteLag > 0 {
		q := r.QuoteLag
		p("")
		p("quote lag (how far behind the collector the older quote of each row read was, at each poll)")
		p("  readings=%d changes=%d p50=%s p95=%s max=%s limit=%s",
			q.Samples, r.QuoteChanges, q.P50.Round(time.Millisecond), q.P95.Round(time.Millisecond), q.Max.Round(time.Millisecond), r.Spec.MaxQuoteLag)
	}

	writeVerdict(w, r.Violations, r.Mode, r.LogTail)
}

func roundedPct(d decimal.Decimal) string { return d.Round(6).String() }
