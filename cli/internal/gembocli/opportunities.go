package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const opportunitiesUsage = `Usage:
  gembo opportunities funding [flags]    funding-rate opportunities, highest APR first
  gembo opportunities spread [flags]     price-spread opportunities, highest net spread first
  gembo opportunities simulate funding   expected P&L of a funding position held for a time
  gembo opportunities simulate spread    expected P&L of a spread trade that closes at a target
`

// defaultOpportunityLimit is how many rows are shown when -limit is not given.
// The API holds every pair of venues for every symbol, hundreds of rows; this is
// what a screen shows, and a cut-off list says so.
const defaultOpportunityLimit = 20

const (
	kindFunding = "funding"
	kindSpread  = "spread"
)

// The orders of -sort: the API's own, the most paid over 7 days first, and the
// cheapest book round trip first.
const (
	sortAPR    = "apr"
	sortPaid7d = "paid7d"
	sortBookRT = "book-rt"
)

func (a *app) opportunities(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("opportunities needs a subcommand\n\n%s", opportunitiesUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case kindFunding, kindSpread:
		return a.opportunitiesList(ctx, sub, rest)
	case "simulate":
		return a.simulate(ctx, rest)
	}
	return usagef("unknown opportunities subcommand %q\n\n%s", sub, opportunitiesUsage)
}

// topDescription says what top $ is, for both lists.
const topDescription = `  top $          the most that both legs can trade at the quoted prices, in
                 USD: the smaller of the two sides at the best price, going in
                 (and, without -short, coming out). It is one level of the
                 book, so more may rest behind it. -min-top-usd hides a row
                 whose value to go in is less, or is not known (` + noValue + `)
`

const fundingDescription = `List the funding-rate opportunities Gembo has computed: go long on the exchange
where the funding rate is lower and short where it is higher, and be paid the
difference at each settlement. They are ranked as the API ranks its list,
highest APR first; the filters and -sort below are applied here.

Each row shows both legs' bid, ask, mark price, funding rate, interval, next
funding time and taker fee, and how old each quote and funding rate is, as of
the API's clock. Compare them with the venues' own screens before opening.
Every row ends with the positions open command that enters it.

  APR            the net funding rate for a year, in percent
  paid 24h, 7d   what the pair actually paid over the last 24 hours and 7
                 days, as a year's rate to set beside the APR
  against 7d     how many of the 8-hour periods of the last 7 days it paid the
                 wrong way in, like 3/21
  net APR        APR less one round trip of taker fees, taken once for the
                 year: a position held for a day pays all of that cost against
                 one day of funding
  net rate       the funding rate of the short leg less the long leg's, for 8
                 hours, in percent
  open spread    what the legs' quotes give up or gain on entry, in percent
  book RT        what opening and closing at once loses to the two books'
                 widths, before fees, in percent: the open spread less the exit
                 spread. It is never above 0, and it is not the round-trip
                 fees. ` + noValue + ` where the API does not know it
  next payment   the funding that falls due next, in percent of the size
` + topDescription + `
The exit spread, shown in each row's block, is what closing now would cost at
the same quotes, in percent, where positive is a cost: (short ask - long bid)
over their midpoint, the unit a spread position's target and stop-loss are set
in. -min-book-rt -0.3 hides a row that would lose more than 0.3% to the books
alone, and a row with no book round trip.

What was paid shows ` + noValue + ` where the stored history of either leg does not cover
the time; -json says why. Such a row is not taken as 0: it fails
-min-paid-apr-7d and -max-against-7d, and -sort paid7d puts it last. Paid is
not earned: price moves and fees are not in it, and it is no forecast.

A quote whose age cannot be told is hidden by -max-age: it is not taken as fresh.

REF names a row for positions open: 6 characters of a hash of the strategy, the
symbol and the two legs, the same for as long as the row is listed.
` + watchDescription + `-short keeps a watched list to one screen.
`

const spreadDescription = `List the price-spread opportunities Gembo has computed: buy (go long) on the
exchange where the ask is lower and sell (go short) where the bid is higher.
They are ranked as the API ranks its list, highest net spread first, and the
filters below are applied here.

Each row shows the two prices and how old each quote is, as of the API's clock.
Compare them with the venues' own screens before opening. Every row ends with
the positions open command that enters it, with the exit spreads left for you:
a position with a -target-spread or -stop-loss-spread is a spread position, and
one without is a funding position.

  spread       what selling at the bid and buying at the ask gives, in percent
  exit         what closing now would cost at the same quotes, in percent,
               where positive is a cost: selling the buy leg at its bid and
               buying back the sell leg at its ask, over their midpoint. It is
               the unit of -target-spread and -stop-loss-spread
  book RT      what opening and closing at once loses to the two books'
               widths, before fees: spread less exit. It is never above 0, and
               it is not the round-trip fees
  fees         taker fees on both legs, to open and again to close, in percent
  net spread   spread less fees
` + topDescription + `
exit and book RT show ` + noValue + ` where the API does not know them. -min-book-rt -0.3
hides a row that would lose more than 0.3% to the books alone, and a row with
no book round trip.

A quote whose age cannot be told is hidden by -max-age: it is not taken as fresh.

REF names a row for positions open, which also needs -target-spread or
-stop-loss-spread to open a spread position.
` + watchDescription + `-short keeps a watched list to one screen.
`

// opportunityFilter is what the operator asked to see. The API takes no query
// for any of it (what it takes is the exact symbol of a lookup, see readRows,
// and the page of a read of every row, see eachOpportunity), so every row is
// filtered here.
type opportunityFilter struct {
	exchange, symbol string
	maxAge           time.Duration
	recommended      bool
	minAPR           *decimal.Decimal
	minNetAPR        *decimal.Decimal
	minSpread        *decimal.Decimal
	minNetSpread     *decimal.Decimal
	minTopUSD        *decimal.Decimal // of the value to go in, on both kinds
	minBookRT        *decimal.Decimal // of the book round trip, never above 0, on both kinds
	// On what the pair paid; see paid.go.
	minPaidAPR7d *decimal.Decimal
	maxAgainst7d *int
	completeOnly bool
}

// opportunityRow is one row as the API wrote it, and as it was read.
type opportunityRow struct {
	raw json.RawMessage
	arb Arbitrage
}

// legs are the exchange to go long on and the one to go short on.
func (r opportunityRow) legs() (long, short string) {
	switch {
	case r.arb.Funding != nil:
		return r.arb.Funding.Long.ExchangeID, r.arb.Funding.Short.ExchangeID
	case r.arb.Spread != nil:
		return r.arb.Spread.BuyExchangeID, r.arb.Spread.SellExchangeID
	}
	return "", ""
}

func (r opportunityRow) quotes() []QuoteTimes {
	switch {
	case r.arb.Funding != nil:
		return []QuoteTimes{r.arb.Funding.Long.Quote, r.arb.Funding.Short.Quote}
	case r.arb.Spread != nil:
		return []QuoteTimes{r.arb.Spread.BuyQuote, r.arb.Spread.SellQuote}
	}
	return nil
}

// quoteAge is how old a quote is by the venue's own time, as the API judges a
// quote's age, as of the API's time. A quote with no time of its own, or a reply
// with no time, has an age that is not known.
func quoteAge(q QuoteTimes, now time.Time) (time.Duration, bool) {
	if q.SourceTime.IsZero() || now.IsZero() {
		return 0, false
	}
	return max(0, now.Sub(q.SourceTime)), true
}

// bookRoundTrip is what opening and closing at once loses to the books, in
// percent, never positive. The API works it out with the exit spread (issue
// #236) and gembo has no formula of its own; it is null when the API does not
// know it.
func (r opportunityRow) bookRoundTrip() decimal.NullDecimal {
	switch {
	case r.arb.Funding != nil:
		return r.arb.Funding.BookRoundTripPct
	case r.arb.Spread != nil:
		return r.arb.Spread.BookRoundTripPct
	}
	return decimal.NullDecimal{}
}

// priceOrDash prints a price the API may not have served: an offer from before
// the closing prices were (issue #236) has none, and no price is 0.
func priceOrDash(d decimal.Decimal) string {
	if d.IsZero() {
		return noValue
	}
	return dec(d)
}

// nullPct prints a percent that may not be known.
func nullPct(d decimal.NullDecimal) string {
	if !d.Valid {
		return noValue
	}
	return pct(d.Decimal)
}

// topUSD is what both legs can trade at the quoted prices, going in and coming
// out, in USD.
func (r opportunityRow) topUSD() (entry, exit decimal.NullDecimal) {
	switch {
	case r.arb.Funding != nil:
		return r.arb.Funding.EntryTopUSD, r.arb.Funding.ExitTopUSD
	case r.arb.Spread != nil:
		return r.arb.Spread.EntryTopUSD, r.arb.Spread.ExitTopUSD
	}
	return entry, exit
}

// oldestQuoteAge is the age of the older quote of the row, not known when either
// quote's is not.
func (r opportunityRow) oldestQuoteAge(now time.Time) (time.Duration, bool) {
	var oldest time.Duration
	for _, q := range r.quotes() {
		age, ok := quoteAge(q, now)
		if !ok {
			return 0, false
		}
		oldest = max(oldest, age)
	}
	return oldest, true
}

func (f opportunityFilter) keep(r opportunityRow, now time.Time) bool {
	long, short := r.legs()
	if f.exchange != "" && !strings.EqualFold(f.exchange, long) && !strings.EqualFold(f.exchange, short) {
		return false
	}
	if f.symbol != "" && !symbolMatches(f.symbol, r.arb.Symbol) {
		return false
	}
	if f.maxAge > 0 {
		if age, ok := r.oldestQuoteAge(now); !ok || age > f.maxAge {
			return false
		}
	}
	// A value that is not known is not taken as enough.
	if f.minTopUSD != nil {
		if entry, _ := r.topUSD(); !entry.Valid || entry.Decimal.LessThan(*f.minTopUSD) {
			return false
		}
	}
	if f.minBookRT != nil {
		if rt := r.bookRoundTrip(); !rt.Valid || rt.Decimal.LessThan(*f.minBookRT) {
			return false
		}
	}
	if fu := r.arb.Funding; fu != nil {
		switch {
		case f.recommended && !fu.Recommended,
			f.minAPR != nil && fu.APR.LessThan(*f.minAPR),
			f.minNetAPR != nil && fu.Fees.NetAPRAfterFees.LessThan(*f.minNetAPR),
			!f.keepPaid(fu.History):
			return false
		}
	}
	if sp := r.arb.Spread; sp != nil {
		switch {
		case f.minSpread != nil && sp.SpreadPct.LessThan(*f.minSpread),
			f.minNetSpread != nil && sp.NetSpreadPct.LessThan(*f.minNetSpread):
			return false
		}
	}
	return true
}

// symbolMatches is whether a symbol is the one asked for, by its whole name or
// by its base coin: "BTC" is "BTC/USDT:USDT", and is not "WBTC/USDT:USDT".
func symbolMatches(want, symbol string) bool {
	base, _, _ := strings.Cut(symbol, "/")
	return strings.EqualFold(want, symbol) || strings.EqualFold(want, base)
}

func optionalDecimal(flagName, value string) (*decimal.Decimal, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	d, err := decimal.NewFromString(strings.TrimSpace(value))
	if err != nil {
		return nil, usagef("-%s %q is not a number", flagName, value)
	}
	return &d, nil
}

func (a *app) opportunitiesList(ctx context.Context, kind string, args []string) error {
	var f opportunityFilter
	var short bool
	var limit int
	var w watchFlags
	var minAPR, minNetAPR, minSpread, minNetSpread, minPaidAPR7d, minTopUSD, minBookRT string
	var maxAgainst7d int
	sortBy := sortAPR
	description := fundingDescription
	if kind == kindSpread {
		description = spreadDescription
	}
	fs := a.flags("opportunities "+kind, "gembo opportunities "+kind+" [flags]", description)
	fs.StringVar(&f.exchange, "exchange", "", "only rows with this exchange on either leg")
	fs.StringVar(&f.symbol, "symbol", "", "only this symbol, like BTC/USDT:USDT, or a base coin like BTC")
	fs.DurationVar(&f.maxAge, "max-age", 0, "hide a row whose older quote is older than this, like 10s; 0 hides none")
	fs.IntVar(&limit, "limit", defaultOpportunityLimit, "show at most this many rows; 0 shows all (with -json, every row unless -limit is given)")
	fs.BoolVar(&short, "short", false, "one line per row, without the legs")
	fs.StringVar(&minTopUSD, "min-top-usd", "", "only rows where both legs can trade at least this many USD at the quoted prices going in")
	fs.StringVar(&minBookRT, "min-book-rt", "", "only rows whose book round trip is at least this, in percent; it is never above 0, so -0.3 hides a row that loses more than 0.3% to the books")
	w.register(fs)
	if kind == kindFunding {
		fs.BoolVar(&f.recommended, "recommended", false, "only rows the API recommends: a positive net funding rate and a non-negative open spread")
		fs.StringVar(&minAPR, "min-apr", "", "only rows with at least this APR, in percent")
		fs.StringVar(&minNetAPR, "min-net-apr", "", "only rows with at least this net APR after fees, in percent")
		fs.StringVar(&minPaidAPR7d, "min-paid-apr-7d", "", "only rows that paid at least this APR over the last 7 days, in percent")
		fs.IntVar(&maxAgainst7d, "max-against-7d", 0, "only rows that paid the wrong way in at most this many 8-hour periods of the last 7 days")
		fs.BoolVar(&f.completeOnly, "complete-only", false, "only rows whose history covers the last 7 days")
		fs.StringVar(&sortBy, "sort", sortAPR, "apr, the API's order; paid7d, the most paid over the last 7 days first; or book-rt, the cheapest book round trip first")
	} else {
		fs.StringVar(&minSpread, "min-spread", "", "only rows with at least this spread, in percent")
		fs.StringVar(&minNetSpread, "min-net-spread", "", "only rows with at least this net spread after fees, in percent")
	}
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("opportunities %s takes flags only, not %q", kind, rest[0])
	}
	if err := w.check(fs); err != nil {
		return err
	}
	limitSet := flagSet(fs, "limit")
	if limit < 0 {
		return usagef("-limit must not be negative")
	}
	if f.maxAge < 0 {
		return usagef("-max-age must not be negative")
	}
	if flagSet(fs, "max-against-7d") {
		if maxAgainst7d < 0 {
			return usagef("-max-against-7d must not be negative")
		}
		f.maxAgainst7d = &maxAgainst7d
	}
	if sortBy != sortAPR && sortBy != sortPaid7d && sortBy != sortBookRT {
		return usagef("-sort must be %s, %s or %s, not %q", sortAPR, sortPaid7d, sortBookRT, sortBy)
	}
	f.exchange, f.symbol = strings.ToLower(strings.TrimSpace(f.exchange)), strings.TrimSpace(f.symbol)
	for _, n := range []struct {
		name, value string
		into        **decimal.Decimal
	}{
		{"min-apr", minAPR, &f.minAPR}, {"min-net-apr", minNetAPR, &f.minNetAPR},
		{"min-spread", minSpread, &f.minSpread}, {"min-net-spread", minNetSpread, &f.minNetSpread},
		{"min-paid-apr-7d", minPaidAPR7d, &f.minPaidAPR7d},
		{"min-top-usd", minTopUSD, &f.minTopUSD},
		{"min-book-rt", minBookRT, &f.minBookRT},
	} {
		d, err := optionalDecimal(n.name, n.value)
		if err != nil {
			return err
		}
		*n.into = d
	}

	view := opportunityView{short: short, limit: limit, limitSet: limitSet, sort: sortBy}
	return a.printOrWatch(ctx, w, func(ctx context.Context) (reading, error) {
		return a.readOpportunities(ctx, kind, f, view)
	})
}

// opportunityView is how much of the rows that pass the filter is shown, and in
// what order.
type opportunityView struct {
	short    bool
	limit    int
	limitSet bool
	sort     string // -sort: sortAPR, the order of the API, or another
}

// rankOf is what a list of opportunities is ranked by, highest first: a funding
// opportunity's APR, a spread's net spread. It is the API's own order for the
// list that it does not serve in pages (the backend's
// TestGemboCLIRanksAsTheAPIDoes holds the two together).
func rankOf(r opportunityRow) decimal.Decimal {
	if r.arb.Funding != nil {
		return r.arb.Funding.APR
	}
	if r.arb.Spread != nil {
		return r.arb.Spread.NetSpreadPct
	}
	return decimal.Zero
}

// rankRows puts rows in the order of the API's list: the best first. A tie keeps
// the order the rows came in, which is that of the pairs, as the API's does.
func rankRows(rows []opportunityRow) {
	slices.SortStableFunc(rows, func(x, y opportunityRow) int { return rankOf(y).Cmp(rankOf(x)) })
}

func (a *app) readOpportunities(ctx context.Context, kind string, f opportunityFilter, view opportunityView) (reading, error) {
	// The list is read a page at a time: it holds a row for every pair of venues
	// of every symbol, and it is ranked here, since a page is not (issue #231).
	var all, matching []opportunityRow
	malformed := 0
	now, err := a.eachOpportunity(ctx, kind, func(raw json.RawMessage) error {
		row, ok, err := parseOpportunityRow(kind, raw)
		if err != nil {
			return err
		}
		// A row without the body of its kind has nothing to show, and is not
		// shown as zeros.
		if !ok {
			malformed++
			return nil
		}
		all = append(all, row)
		return nil
	})
	if err != nil {
		return reading{}, err
	}
	rankRows(all)
	for _, row := range all {
		if f.keep(row, now) {
			matching = append(matching, row)
		}
	}
	// Before the cut-off, so that -limit keeps the most paid. Stable: rows that
	// paid the same stay as the API ranked them.
	switch view.sort {
	case sortPaid7d:
		slices.SortStableFunc(matching, morePaidFirst)
	case sortBookRT:
		slices.SortStableFunc(matching, cheaperBookRoundTripFirst)
	}
	shown := matching
	// The default cut-off is for a screen. A script that reads -json gets every
	// row, unless it asked for fewer.
	if view.limit > 0 && (!a.asJSON || view.limitSet) && len(shown) > view.limit {
		shown = shown[:view.limit]
	}
	kept := make([]json.RawMessage, len(shown))
	for i, r := range shown {
		kept[i] = r.raw
	}
	data, err := json.Marshal(kept)
	if err != nil {
		return reading{}, fmt.Errorf("encode output: %w", err)
	}
	var out bytes.Buffer
	a.renderOpportunities(&out, kind, shown, len(matching), len(all), malformed, now, view)
	return reading{text: out.Bytes(), data: data}, nil
}

func (a *app) renderOpportunities(out *bytes.Buffer, kind string, shown []opportunityRow, matching, all, malformed int, now time.Time, view opportunityView) {
	order := "highest APR first"
	switch {
	case kind == kindSpread:
		order = "highest net spread first"
	case view.sort == sortPaid7d:
		order = "most paid over 7 days first"
	case view.sort == sortBookRT:
		order = "cheapest book round trip first"
	}
	fmt.Fprintf(out, "%s opportunities on %s, as of %s (%s; ages are as of then)\n", strings.ToUpper(kind[:1])+kind[1:], a.target, ts(now), order)
	if malformed > 0 {
		fmt.Fprintf(out, "%d row(s) without the %s data the API should hold were left out\n", malformed, kind)
	}
	switch {
	case all == 0:
		fmt.Fprintf(out, "none: the API holds no %s opportunity\n", kind)
		return
	case len(shown) == 0:
		fmt.Fprintf(out, "none match the filters (%d in all)\n", all)
		return
	}
	switch {
	case view.short && kind == kindFunding:
		renderFundingShort(out, shown, now)
	case view.short:
		renderSpreadShort(out, shown, now)
	default:
		for i, r := range shown {
			if kind == kindFunding {
				a.renderFundingBlock(out, i+1, r, now)
			} else {
				a.renderSpreadBlock(out, i+1, r, now)
			}
		}
	}
	if len(shown) < matching {
		fmt.Fprintf(out, "showing %d of %d matching (%d in all): -limit 0 shows every row\n", len(shown), matching, all)
	} else if matching < all {
		fmt.Fprintf(out, "%d matching of %d in all\n", matching, all)
	}
}

// cheaperBookRoundTripFirst orders rows by the book round trip, the one that
// loses least first: the value closest to 0, since it is never positive. A row
// that does not know comes after every row that does.
func cheaperBookRoundTripFirst(a, b opportunityRow) int {
	x, y := a.bookRoundTrip(), b.bookRoundTrip()
	switch {
	case x.Valid && y.Valid:
		return y.Decimal.Cmp(x.Decimal)
	case x.Valid:
		return -1
	case y.Valid:
		return 1
	}
	return 0
}

// pct prints a number that is already in percent.
func pct(d decimal.Decimal) string { return d.Round(4).String() + "%" }

// topText prints a value at the touch in three digits, rounded down, so that a
// row never reads as holding more than it does or than -min-top-usd kept it
// for: 950, 38.5k, 1.04M.
func topText(v decimal.NullDecimal) string {
	if !v.Valid {
		return noValue
	}
	for _, unit := range []struct {
		exp    int32
		suffix string
	}{{9, "B"}, {6, "M"}, {3, "k"}} {
		n := v.Decimal.Shift(-unit.exp)
		if n.LessThan(decimal.NewFromInt(1)) {
			continue
		}
		places := int32(2)
		switch {
		case n.GreaterThanOrEqual(decimal.NewFromInt(100)):
			places = 0
		case n.GreaterThanOrEqual(decimal.NewFromInt(10)):
			places = 1
		}
		return n.Truncate(places).String() + unit.suffix
	}
	return v.Decimal.Truncate(0).String()
}

// topLine is the line of a row's block that says what the books hold.
func (r opportunityRow) topLine() string {
	entry, exit := r.topUSD()
	return fmt.Sprintf("   top $ %s to go in, %s to come out (both legs, at the quoted prices)\n", topText(entry), topText(exit))
}

// signedFractionPct prints a fraction as a percent with a plus for a gain.
func signedFractionPct(d decimal.Decimal) string {
	p := d.Mul(decimal.NewFromInt(100))
	if p.IsPositive() {
		return "+" + p.String() + "%"
	}
	return p.String() + "%"
}

func ageText(age time.Duration, ok bool) string {
	if !ok {
		return "?"
	}
	return spanText(age)
}

func quoteAgeText(q QuoteTimes, now time.Time) string {
	age, ok := quoteAge(q, now)
	return ageText(age, ok)
}

func sinceText(t, now time.Time) string {
	if t.IsZero() || now.IsZero() {
		return "?"
	}
	return spanText(max(0, now.Sub(t)))
}

func (r opportunityRow) computedText(now time.Time) string {
	return sinceText(r.arb.UpdatedAt, now)
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9/:._+-]+$`)

// shellWord makes a word of text from the API safe to paste into a shell.
func shellWord(s string) string {
	s = clean(s)
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (a *app) openHint(symbol, long, short, extra string) string {
	return a.command(fmt.Sprintf("positions open -symbol %s -long %s -short %s -size SIZE%s",
		shellWord(symbol), shellWord(long), shellWord(short), extra))
}

func nextPaymentText(p NextPaymentInfo, now time.Time) string {
	if p.At.IsZero() {
		return "none scheduled"
	}
	who := fmt.Sprintf("on %s (%s)", clean(p.ExchangeID), clean(p.Side))
	if p.ExchangeID == "both" {
		who = "on both legs together"
	}
	when := ts(p.At)
	if !now.IsZero() {
		when += " (" + relTime(p.At, now) + ")"
	}
	return fmt.Sprintf("%s, %s: %s of the size", when, who, signedFractionPct(p.PaymentPct))
}

func (a *app) renderFundingBlock(out *bytes.Buffer, n int, r opportunityRow, now time.Time) {
	f := r.arb.Funding
	rec := ""
	if f.Recommended {
		rec = "  RECOMMENDED"
	}
	fmt.Fprintf(out, "\n%d. %s   long %s, short %s%s   REF %s\n", n, clean(r.arb.Symbol), clean(f.Long.ExchangeID), clean(f.Short.ExchangeID), rec, r.ref())
	fmt.Fprintf(out, "   APR %s, net APR after fees %s (round trip %s); net rate %s per 8h; open spread %s; exit spread %s, book round trip %s\n",
		pct(f.APR), pct(f.Fees.NetAPRAfterFees), pct(f.Fees.RoundTripFeesPct), fractionPct(f.NetRate8h), pct(f.OpenSpread),
		nullPct(f.ExitSpread), nullPct(f.BookRoundTripPct))
	day, week := paidAPRs(f.History)
	fmt.Fprintf(out, "   paid 24h %s, paid 7d %s (APR); against 7d %s\n", paidText(day), paidText(week), againstText(f.History))
	out.WriteString(r.topLine())
	fmt.Fprintf(out, "   next payment %s\n", nextPaymentText(f.NextPayment, now))
	if f.Timing != nil {
		fmt.Fprintf(out, "   next of each leg: %s\n", legsNextText(f.Timing, now))
	}
	fmt.Fprintf(out, "   enter %s\n", entryText(f.Timing, now))
	tw := newTable(out)
	tw.row("   LEG\tEXCHANGE\tBID\tASK\tMARK\tFUNDING RATE\tINTERVAL\tNEXT FUNDING\tTAKER FEE\tQUOTE AGE\tFUNDING AGE")
	for _, leg := range []struct {
		name string
		l    ArbitrageLeg
	}{{"long", f.Long}, {"short", f.Short}} {
		l := leg.l
		tw.row("   %s\t%s\t%s\t%s\t%s\t%s\t%dh\t%s\t%s\t%s\t%s", leg.name, clean(l.ExchangeID), dec(l.Bid), dec(l.Ask), dec(l.MarkPrice),
			fractionPct(l.FundingRate), l.IntervalHours, ts(l.NextFundingAt), pct(l.TakerFeePct), quoteAgeText(l.Quote, now), sinceText(l.FundingFetchedAt, now))
	}
	tw.flush()
	fmt.Fprintf(out, "   computed %s ago\n", r.computedText(now))
	fmt.Fprintf(out, "   open: %s\n", a.openHint(r.arb.Symbol, f.Long.ExchangeID, f.Short.ExchangeID, ""))
}

func (a *app) renderSpreadBlock(out *bytes.Buffer, n int, r opportunityRow, now time.Time) {
	s := r.arb.Spread
	fmt.Fprintf(out, "\n%d. %s   buy (long) %s, sell (short) %s   REF %s\n", n, clean(r.arb.Symbol), clean(s.BuyExchangeID), clean(s.SellExchangeID), r.ref())
	fmt.Fprintf(out, "   spread %s, round-trip fees %s, net spread %s\n", pct(s.SpreadPct), pct(s.Fees.RoundTripFeesPct), pct(s.NetSpreadPct))
	fmt.Fprintf(out, "   exit spread %s now (the unit of a target and stop-loss), book round trip %s\n", nullPct(s.ExitSpreadPct), nullPct(s.BookRoundTripPct))
	out.WriteString(r.topLine())
	tw := newTable(out)
	// Each side's other price is the one closing trades at (issue #236).
	tw.row("   SIDE\tEXCHANGE\tPRICE\tQUOTE AGE")
	tw.row("   buy\t%s\task %s, bid %s\t%s", clean(s.BuyExchangeID), dec(s.BuyAsk), priceOrDash(s.BuyBid), quoteAgeText(s.BuyQuote, now))
	tw.row("   sell\t%s\tbid %s, ask %s\t%s", clean(s.SellExchangeID), dec(s.SellBid), priceOrDash(s.SellAsk), quoteAgeText(s.SellQuote, now))
	tw.flush()
	fmt.Fprintf(out, "   computed %s ago\n", r.computedText(now))
	fmt.Fprintf(out, "   open: %s\n", a.openHint(r.arb.Symbol, s.BuyExchangeID, s.SellExchangeID, " -target-spread TARGET -stop-loss-spread STOP"))
}

func renderFundingShort(out *bytes.Buffer, rows []opportunityRow, now time.Time) {
	tw := newTable(out)
	tw.row("REF\tSYMBOL\tLONG\tSHORT\tAPR\tPAID 7D\tNET APR\tNET RATE 8H\tOPEN SPREAD\tBOOK RT\tTOP $\tNEXT PAYMENT\tENTER\tQUOTE AGE\tREC")
	for _, r := range rows {
		f := r.arb.Funding
		age, ok := r.oldestQuoteAge(now)
		next := "-"
		if !f.NextPayment.At.IsZero() {
			next = ts(f.NextPayment.At)
		}
		_, week := paidAPRs(f.History)
		tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", r.ref(), clean(r.arb.Symbol), clean(f.Long.ExchangeID), clean(f.Short.ExchangeID),
			pct(f.APR), paidText(week), pct(f.Fees.NetAPRAfterFees), fractionPct(f.NetRate8h), pct(f.OpenSpread), nullPct(f.BookRoundTripPct), topText(f.EntryTopUSD), next, entryShort(f.Timing), ageText(age, ok), yesNo(f.Recommended))
	}
	tw.flush()
}

func renderSpreadShort(out *bytes.Buffer, rows []opportunityRow, now time.Time) {
	tw := newTable(out)
	tw.row("REF\tSYMBOL\tBUY (LONG)\tSELL (SHORT)\tBUY ASK\tSELL BID\tSPREAD\tEXIT\tBOOK RT\tFEES\tNET SPREAD\tTOP $\tQUOTE AGE")
	for _, r := range rows {
		s := r.arb.Spread
		age, ok := r.oldestQuoteAge(now)
		tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", r.ref(), clean(r.arb.Symbol), clean(s.BuyExchangeID), clean(s.SellExchangeID),
			dec(s.BuyAsk), dec(s.SellBid), pct(s.SpreadPct), nullPct(s.ExitSpreadPct), nullPct(s.BookRoundTripPct), pct(s.Fees.RoundTripFeesPct), pct(s.NetSpreadPct), topText(s.EntryTopUSD), ageText(age, ok))
	}
	tw.flush()
}
