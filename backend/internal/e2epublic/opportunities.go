package e2epublic

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// This file is the e2e's judgement of the opportunities that arbitrage-worker
// builds from several venues' data and the API serves (issue #238). Like check.go
// it writes the definitions out instead of calling the domain code that makes
// the figures, so a change to that code cannot change what is measured with it.

var (
	two     = decimal.NewFromInt(2)
	hundred = decimal.NewFromInt(100)

	// spreadTolerance is how far, in percentage points, a served spread may be
	// from the one rebuilt from its quotes. The two divide the same numbers; this
	// only allows for the precision a decimal division keeps (16 places).
	spreadTolerance = decimal.RequireFromString("0.000000001")
)

// DefaultMaxQuoteLag is how far behind the collector the quotes in a served
// opportunity may be: Gembo's own share of the delay, which the target of issue
// #249 puts at 500 ms for the 95th percentile.
const DefaultMaxQuoteLag = 500 * time.Millisecond

// Kinds of opportunity, as the API names them in its routes.
var opportunityKinds = []domain.ArbitrageType{domain.ArbitrageTypeFunding, domain.ArbitrageTypeSpread}

// OpportunitySpec is what a run of several venues requires of their
// opportunities. Unlike a Spec it has no exchange: the pairs of its venues are
// what is checked.
type OpportunitySpec struct {
	// Exchanges are the venues run together, at least two. Every pair of them
	// must have an opportunity of each kind for each required symbol.
	Exchanges []string
	// Symbols are the instruments every pair must have an opportunity for.
	Symbols []string
	// Window is how long the API is observed once it is up.
	Window       time.Duration
	PollInterval time.Duration
	// MaxQuoteLag is how far behind the collector the quotes of a served
	// opportunity may be, by the 95th percentile of the readings: at each poll,
	// for each row read, the time since the collector had the older of the row's
	// two quotes (QuoteTimes.ReceivedAt), which is how long the newest change it
	// does not carry has been waiting at least (issue #249). A row that carries a
	// quote no older than the limit reflects every change that is older than it,
	// so a change that took longer than the limit to be served is seen as a lag
	// above it. Zero does not check it, as in a run on live data, where the
	// quotes change as they please. A run that checks it has the replay move the
	// required symbols' quotes on every emission, and needs MinQuoteChanges of
	// them to have been seen: a check of quotes that do not change says nothing.
	MaxQuoteLag     time.Duration
	MinQuoteChanges int
	// The quote-quality thresholds the processes under test are started with.
	MaxTickerAge  time.Duration
	MaxFundingAge time.Duration
	MaxFutureSkew time.Duration
}

// DefaultOpportunitySpec returns the requirements for the pairs of exchanges,
// with the product's default quote-quality thresholds.
func DefaultOpportunitySpec(exchanges []string) OpportunitySpec {
	p := domain.DefaultQualityPolicy()
	return OpportunitySpec{
		Exchanges:       slices.Clone(exchanges),
		Symbols:         slices.Clone(DefaultSymbols),
		Window:          10 * time.Second,
		PollInterval:    100 * time.Millisecond,
		MaxQuoteLag:     DefaultMaxQuoteLag,
		MinQuoteChanges: 20,
		MaxTickerAge:    p.MaxTickerAge,
		MaxFundingAge:   p.MaxFundingAge,
		MaxFutureSkew:   p.MaxFutureSkew,
	}
}

// Policy is the quality policy the processes under test are started with.
func (s OpportunitySpec) Policy() domain.QualityPolicy {
	return domain.QualityPolicy{MaxTickerAge: s.MaxTickerAge, MaxFundingAge: s.MaxFundingAge, MaxFutureSkew: s.MaxFutureSkew}
}

// Validate rejects a spec that cannot produce a meaningful verdict.
func (s OpportunitySpec) Validate() error {
	switch {
	case len(s.Exchanges) < 2:
		return fmt.Errorf("spec: opportunities pair venues, so at least two exchanges are needed, got %d", len(s.Exchanges))
	case len(s.Symbols) == 0:
		return fmt.Errorf("spec: at least one required symbol is needed")
	case s.Window <= 0:
		return fmt.Errorf("spec: window must be positive, got %s", s.Window)
	case s.PollInterval <= 0:
		return fmt.Errorf("spec: poll interval must be positive, got %s", s.PollInterval)
	case s.MaxTickerAge <= 0 || s.MaxFundingAge <= 0:
		return fmt.Errorf("spec: max ticker/funding age must be positive, got %s/%s", s.MaxTickerAge, s.MaxFundingAge)
	case s.MaxFutureSkew < 0:
		return fmt.Errorf("spec: max future skew must not be negative, got %s", s.MaxFutureSkew)
	case s.MaxQuoteLag < 0:
		return fmt.Errorf("spec: max quote lag must not be negative, got %s", s.MaxQuoteLag)
	case s.MaxQuoteLag > 0 && s.MinQuoteChanges <= 0:
		return fmt.Errorf("spec: a check of the quote lag needs the number of changes it must have seen, got %d", s.MinQuoteChanges)
	case s.MaxQuoteLag > 0 && s.PollInterval > s.MaxQuoteLag/2:
		return fmt.Errorf("spec: polling every %s cannot tell a lag of %s from one twice as long", s.PollInterval, s.MaxQuoteLag)
	}
	seen := map[string]bool{}
	for _, ex := range s.Exchanges {
		if ex == "" || seen[ex] {
			return fmt.Errorf("spec: exchange %q is empty or named twice", ex)
		}
		seen[ex] = true
	}
	for _, sym := range s.Symbols {
		if _, _, _, ok := splitPerpSymbol(sym); !ok {
			return fmt.Errorf("spec: symbol %q is not a BASE/QUOTE:SETTLE perpetual", sym)
		}
	}
	return nil
}

// opportunityKey names one opportunity the way the store does: a kind, a
// symbol and the two venues, the alphabetically first one first.
type opportunityKey struct {
	kind   domain.ArbitrageType
	symbol string
	a, b   string
}

func keyOf(op domain.Arbitrage) opportunityKey {
	a, b := op.ExchangeA, op.ExchangeB
	if b < a {
		a, b = b, a
	}
	return opportunityKey{kind: op.Type, symbol: op.Symbol, a: a, b: b}
}

func (k opportunityKey) String() string {
	return fmt.Sprintf("%s %s %s/%s", k.kind, k.symbol, k.a, k.b)
}

// expectedOpportunities is every opportunity the run must serve: each pair of
// its venues, for each required symbol and each kind. Both calculators store an
// opportunity for every pair whose two contracts are trading and quoted, which
// is what a clean run of the required symbols has.
func (s OpportunitySpec) expectedOpportunities() []opportunityKey {
	ids := slices.Clone(s.Exchanges)
	slices.Sort(ids)
	var keys []opportunityKey
	for _, sym := range s.Symbols {
		for _, kind := range opportunityKinds {
			for i := 0; i < len(ids); i++ {
				for j := i + 1; j < len(ids); j++ {
					keys = append(keys, opportunityKey{kind: kind, symbol: sym, a: ids[i], b: ids[j]})
				}
			}
		}
	}
	return keys
}

// spreadQuotes is what the two kinds of opportunity have in common: a long (for
// a spread, buy) leg and a short (sell) one, each with its quotes, and the three
// figures that are about to be checked against them.
type spreadQuotes struct {
	longVenue, shortVenue string
	longBid, longAsk      decimal.Decimal
	shortBid, shortAsk    decimal.Decimal

	entry     decimal.Decimal // open_spread; spread_pct
	exit      decimal.NullDecimal
	roundTrip decimal.NullDecimal
	// names of the served fields, for the details of a violation.
	entryField, exitField string
}

// quotesOf reads the legs out of an opportunity, or says why it cannot.
func quotesOf(op domain.Arbitrage) (spreadQuotes, string) {
	switch op.Type {
	case domain.ArbitrageTypeFunding:
		f := op.Funding
		if f == nil {
			return spreadQuotes{}, "a funding opportunity without its funding body"
		}
		return spreadQuotes{
			longVenue: f.Long.ExchangeID, shortVenue: f.Short.ExchangeID,
			longBid: f.Long.Bid, longAsk: f.Long.Ask, shortBid: f.Short.Bid, shortAsk: f.Short.Ask,
			entry: f.OpenSpread, exit: f.ExitSpread, roundTrip: f.BookRoundTripPct,
			entryField: "open_spread", exitField: "exit_spread",
		}, ""
	case domain.ArbitrageTypeSpread:
		s := op.Spread
		if s == nil {
			return spreadQuotes{}, "a spread opportunity without its spread body"
		}
		// The buy leg is the long one: going in buys at its ask, coming out sells
		// at its bid.
		return spreadQuotes{
			longVenue: s.BuyExchangeID, shortVenue: s.SellExchangeID,
			longBid: s.BuyBid, longAsk: s.BuyAsk, shortBid: s.SellBid, shortAsk: s.SellAsk,
			entry: s.SpreadPct, exit: s.ExitSpreadPct, roundTrip: s.BookRoundTripPct,
			entryField: "spread_pct", exitField: "exit_spread_pct",
		}, ""
	}
	return spreadQuotes{}, fmt.Sprintf("an opportunity of unknown type %q", op.Type)
}

// spreadOf is (a - b) over their midpoint, in percent, from the definition: the
// entry spread is (short bid - long ask) and the exit spread (short ask - long
// bid), each over the midpoint of its own two prices.
func spreadOf(a, b decimal.Decimal) (decimal.Decimal, bool) {
	mid := a.Add(b).Div(two)
	if !mid.IsPositive() {
		return decimal.Zero, false
	}
	return a.Sub(b).Div(mid).Mul(hundred), true
}

// venueQuote is the times of the quote one venue's leg of an opportunity holds.
type venueQuote struct {
	exchange string
	times    domain.QuoteTimes
}

// quoteTimesOf returns the times of the two quotes an opportunity was built on.
func quoteTimesOf(op domain.Arbitrage) []venueQuote {
	switch {
	case op.Type == domain.ArbitrageTypeFunding && op.Funding != nil:
		return []venueQuote{{op.Funding.Long.ExchangeID, op.Funding.Long.Quote}, {op.Funding.Short.ExchangeID, op.Funding.Short.Quote}}
	case op.Type == domain.ArbitrageTypeSpread && op.Spread != nil:
		return []venueQuote{{op.Spread.BuyExchangeID, op.Spread.BuyQuote}, {op.Spread.SellExchangeID, op.Spread.SellQuote}}
	}
	return nil
}

// CheckOpportunity judges one opportunity as the API serves it, from its own
// quotes: it is of the pair it names, its legs hold valid books, its entry and
// exit spreads are what those books give, the exit spread is wider than the
// entry, and the book round trip is the one less the other. It says nothing of
// whether the opportunity should exist or of fees, rates or depth.
func CheckOpportunity(op domain.Arbitrage) []Violation {
	label := keyOf(op).String()
	var vs []Violation
	add := func(kind, format string, args ...any) {
		vs = append(vs, violation(AreaOpportunities, op.Symbol, kind, "%s: %s", label, fmt.Sprintf(format, args...)))
	}

	q, why := quotesOf(op)
	if why != "" {
		return []Violation{violation(AreaOpportunities, op.Symbol, KindOpportunityMalformed, "%s: %s", label, why)}
	}

	// It must be of the pair it names, with the venues in the order the store
	// keeps them, so that a figure read for one pair is not another's.
	if op.ExchangeA >= op.ExchangeB {
		add(KindOpportunityMalformed, "exchange_a %q is not before exchange_b %q", op.ExchangeA, op.ExchangeB)
	}
	venues, pair := []string{q.longVenue, q.shortVenue}, []string{op.ExchangeA, op.ExchangeB}
	slices.Sort(venues)
	slices.Sort(pair)
	if !slices.Equal(venues, pair) {
		add(KindOpportunityMalformed, "its legs are on %s and %s, not on %s and %s", q.longVenue, q.shortVenue, op.ExchangeA, op.ExchangeB)
	}

	// Rebuilding from a book that is not one would prove nothing.
	validBook := true
	for _, leg := range []struct {
		venue    string
		bid, ask decimal.Decimal
	}{{q.longVenue, q.longBid, q.longAsk}, {q.shortVenue, q.shortBid, q.shortAsk}} {
		if !leg.bid.IsPositive() || !leg.ask.IsPositive() || !leg.bid.LessThan(leg.ask) {
			add(KindOpportunityQuote, "%s leg has bid %s and ask %s, want 0 < bid < ask", leg.venue, leg.bid, leg.ask)
			validBook = false
		}
	}

	if validBook {
		if entry, ok := spreadOf(q.shortBid, q.longAsk); !ok || q.entry.Sub(entry).Abs().GreaterThan(spreadTolerance) {
			add(KindEntrySpread, "%s is %s, the quotes give %s (short bid %s, long ask %s)",
				q.entryField, q.entry, entry, q.shortBid, q.longAsk)
		}
		if !q.exit.Valid {
			add(KindExitSpreadMissing, "%s is not served", q.exitField)
		} else if exit, ok := spreadOf(q.shortAsk, q.longBid); !ok || q.exit.Decimal.Sub(exit).Abs().GreaterThan(spreadTolerance) {
			add(KindExitSpread, "%s is %s, the quotes give %s (short ask %s, long bid %s)",
				q.exitField, q.exit.Decimal, exit, q.shortAsk, q.longBid)
		}
	}

	if q.exit.Valid && !q.exit.Decimal.GreaterThan(q.entry) {
		add(KindExitNotWider, "%s %s is not above %s %s: closing cannot cost less than opening", q.exitField, q.exit.Decimal, q.entryField, q.entry)
	}
	switch {
	case !q.roundTrip.Valid:
		add(KindBookRTMissing, "book_round_trip_pct is not served")
	case q.exit.Valid && !q.roundTrip.Decimal.Equal(q.entry.Sub(q.exit.Decimal)):
		add(KindBookRT, "book_round_trip_pct is %s, %s %s less %s %s is %s",
			q.roundTrip.Decimal, q.entryField, q.entry, q.exitField, q.exit.Decimal, q.entry.Sub(q.exit.Decimal))
	}
	return vs
}

// OpportunityData is everything observed during a run of several venues, ready
// to be judged.
type OpportunityData struct {
	// Rows are both lists as the API served them whole at the end of the window.
	Rows []domain.Arbitrage
	// Faults are what the rows read while the window ran were found to be.
	Faults []OpportunityFault
	// Polls is how many readings of the required symbols the window held.
	Polls int
	// QuoteLags are the readings of how far behind the collector a row's older
	// quote was, one for each row read at each poll of a required symbol.
	// QuoteChanges is how many times a row was seen with a newer quote than the
	// one it had before: how often the quotes moved, which a run that checks the
	// lag needs to have been often.
	QuoteChanges int
	QuoteLags    []time.Duration
	// ListErr says why Rows could not be read, if they could not.
	ListErr string
	// Extra holds violations found while gathering: an exited process, a failed
	// request.
	Extra []Violation
}

// OpportunityFault is a violation found in a row, with the kind of opportunity
// the row was, which the violation alone does not say.
type OpportunityFault struct {
	Kind domain.ArbitrageType
	Violation
}

// slot is one required symbol's opportunities of one kind.
type slot struct {
	symbol string
	kind   domain.ArbitrageType
}

// OpportunityEvidence is what one kind of opportunity looks like for a required
// symbol.
type OpportunityEvidence struct {
	Symbol   string
	Kind     domain.ArbitrageType
	Expected int // pairs of the venues
	Served   int // of them, with a row
	// MinRT and MaxRT bound the served book round trips, in percent.
	MinRT, MaxRT decimal.NullDecimal
	OK           bool
}

// OpportunityReport is the verdict of a run of several venues plus the evidence
// behind it.
type OpportunityReport struct {
	Spec    OpportunitySpec
	Mode    string
	Commit  string
	Elapsed time.Duration

	// Violations are merged by (area, symbol, kind) and ordered; empty means the
	// run passed.
	Violations []Violation
	Evidence   []OpportunityEvidence
	Rows       int // rows of both lists checked at the end
	Polls      int

	// QuoteLag describes how far behind the collector the quotes of the rows read
	// were; zero when the run did not look.
	QuoteLag QuoteLagEvidence
	// QuoteChanges is how many changes of a quote the polls saw.
	QuoteChanges int

	// LogTail is the end of the process logs, kept on failure.
	LogTail string
}

// QuoteLagEvidence is the distribution of how far behind the collector the quotes
// of the rows read were.
type QuoteLagEvidence struct {
	Samples       int
	P50, P95, Max time.Duration
}

// Passed reports whether no check failed.
func (r OpportunityReport) Passed() bool { return len(r.Violations) == 0 }

// EvaluateOpportunities judges the observed data against the spec. It is pure.
func EvaluateOpportunities(spec OpportunitySpec, d OpportunityData) OpportunityReport {
	rep := OpportunityReport{Spec: spec, Rows: len(d.Rows), Polls: d.Polls}
	var all []Violation
	bad := map[slot]bool{}
	for _, f := range d.Faults {
		all = append(all, f.Violation)
		bad[slot{f.Symbol, f.Kind}] = true
	}

	served := map[opportunityKey]domain.Arbitrage{}
	for _, op := range d.Rows {
		if vs := CheckOpportunity(op); len(vs) > 0 {
			all = append(all, vs...)
			bad[slot{op.Symbol, op.Type}] = true
		}
		served[keyOf(op)] = op
	}

	// A pair that was never served because the list could not be read, or a
	// process died, is not a finding of its own: the reason is, and it is said
	// once instead of under every pair.
	judgeable := d.ListErr == "" && !slices.ContainsFunc(d.Extra, func(v Violation) bool { return v.Kind == KindProcessExited })
	expected := spec.expectedOpportunities()
	if judgeable {
		for _, key := range expected {
			if _, ok := served[key]; !ok {
				all = append(all, violation(AreaOpportunities, key.symbol, KindOpportunityMissing,
					"no %s opportunity for %s and %s, both of which the run serves", key.kind, key.a, key.b))
				bad[slot{key.symbol, key.kind}] = true
			}
		}
	}
	all = append(all, d.Extra...)

	rep.QuoteLag, rep.QuoteChanges = quoteLagOf(d.QuoteLags), d.QuoteChanges
	if spec.MaxQuoteLag > 0 && judgeable {
		switch q := rep.QuoteLag; {
		case d.QuoteChanges < spec.MinQuoteChanges:
			all = append(all, violation(AreaOpportunities, "", KindQuoteLagUnmeasured,
				"%d changes of a quote were seen in the rows of %s, the check needs %d: the quotes did not change, or no row carried them",
				d.QuoteChanges, strings.Join(spec.Symbols, ", "), spec.MinQuoteChanges))
		case q.P95 > spec.MaxQuoteLag:
			all = append(all, violation(AreaOpportunities, "", KindQuoteLag,
				"the quotes of the rows read were %s behind the collector at the 95th percentile (median %s, longest %s, %d readings), the limit is %s",
				q.P95, q.P50, q.Max, q.Samples, spec.MaxQuoteLag))
		}
	}

	rep.Evidence = evidenceOf(spec, expected, served)
	for i, ev := range rep.Evidence {
		rep.Evidence[i].OK = judgeable && !bad[slot{ev.Symbol, ev.Kind}]
	}
	rep.Violations = mergeViolations(all)
	return rep
}

// quoteLagOf summarises the readings of how far behind the quotes were.
func quoteLagOf(lags []time.Duration) QuoteLagEvidence {
	if len(lags) == 0 {
		return QuoteLagEvidence{}
	}
	sorted := slices.Clone(lags)
	slices.Sort(sorted)
	at := func(p int) time.Duration { return sorted[(len(sorted)-1)*p/100] }
	return QuoteLagEvidence{Samples: len(sorted), P50: at(50), P95: at(95), Max: sorted[len(sorted)-1]}
}

// evidenceOf counts, for each required symbol and kind, the pairs served.
func evidenceOf(spec OpportunitySpec, expected []opportunityKey, served map[opportunityKey]domain.Arbitrage) []OpportunityEvidence {
	var out []OpportunityEvidence
	at := map[slot]int{}
	for _, sym := range spec.Symbols {
		for _, kind := range opportunityKinds {
			at[slot{sym, kind}] = len(out)
			out = append(out, OpportunityEvidence{Symbol: sym, Kind: kind})
		}
	}
	for _, key := range expected {
		ev := &out[at[slot{key.symbol, key.kind}]]
		ev.Expected++
		op, ok := served[key]
		if !ok {
			continue
		}
		ev.Served++
		if q, why := quotesOf(op); why == "" && q.roundTrip.Valid {
			rt := q.roundTrip.Decimal
			if !ev.MinRT.Valid || rt.LessThan(ev.MinRT.Decimal) {
				ev.MinRT = decimal.NewNullDecimal(rt)
			}
			if !ev.MaxRT.Valid || rt.GreaterThan(ev.MaxRT.Decimal) {
				ev.MaxRT = decimal.NewNullDecimal(rt)
			}
		}
	}
	return out
}
