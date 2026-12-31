package activity

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// Query is which rows of the list are asked for. From <= at < To, and an empty
// field asks for every one.
type Query struct {
	AccountID string
	Coin      string
	Kind      domain.ActivityKind
	From, To  time.Time
}

// Select returns the rows a query asks for, newest first. A row of two accounts
// is a row of each.
func Select(rows []domain.Activity, q Query) []domain.Activity {
	out := []domain.Activity{}
	for _, row := range rows {
		if (q.Kind == "" || row.Kind == q.Kind) && (q.Coin == "" || row.Coin == q.Coin) &&
			(q.AccountID == "" || of(row, q.AccountID)) && !row.At.Before(q.From) && (q.To.IsZero() || row.At.Before(q.To)) {
			out = append(out, row)
		}
	}
	slices.SortFunc(out, func(a, b domain.Activity) int {
		return cmp.Or(b.At.Compare(a.At), strings.Compare(a.ID, b.ID), strings.Compare(bookName(a), bookName(b)), strings.Compare(a.Coin, b.Coin))
	})
	return out
}

func of(row domain.Activity, accountID string) bool {
	if row.Trading != nil {
		return row.Trading.AccountID == accountID
	}
	return slices.ContainsFunc(row.Movements, func(m domain.Movement) bool { return m.AccountID == accountID })
}

func bookName(row domain.Activity) string {
	if row.Trading == nil {
		return ""
	}
	return row.Trading.AccountID + row.Trading.CredentialID
}

// Span is a period that was read whole.
type Span struct{ From, To time.Time }

const (
	// shortestGap is what is too short to be told, and readLag how far behind the
	// present a reading is as a matter of course: both are read every few minutes.
	shortestGap = time.Minute
	readLag     = 15 * time.Minute
)

// uncovered returns the parts of from..to that no span covers.
func uncovered(from, to time.Time, spans []Span) []Span {
	spans = slices.Clone(spans)
	slices.SortFunc(spans, func(a, b Span) int { return a.From.Compare(b.From) })
	var out []Span
	missing := func(a, b time.Time) {
		if b.Sub(a) >= shortestGap {
			out = append(out, Span{a, b})
		}
	}
	at := from
	for _, s := range spans {
		if !s.To.After(at) {
			continue
		}
		if !s.From.Before(to) {
			break
		}
		if s.From.After(at) {
			missing(at, s.From)
		}
		at = s.To
	}
	if at.Before(to) {
		missing(at, to)
	}
	return out
}

// Source is what is read of one account to make the rows of one kind.
type Source struct {
	AccountID, CredentialID, ExchangeID string
	Kind                                domain.ActivityKind
	Spans                               []Span
	// Reason is why it is not read, and LastProblem why the latest read of it
	// failed, which explains only what is missing up to now.
	Reason, LastProblem string
}

// Gaps says which periods of from..to were not read whole as of now, naming
// together the kinds of one account that miss the same one.
func Gaps(sources []Source, from, to, now time.Time) []domain.ActivityGap {
	live := !to.Before(now)
	if live {
		to = now
	}
	out := []domain.ActivityGap{}
	type key struct {
		account, credential, exchange, reason string
		from, to                              int64
	}
	found := map[key]int{}
	for _, s := range sources {
		for _, span := range uncovered(from, to, s.Spans) {
			reason := s.Reason
			if live && span.To.Equal(to) {
				if span.To.Sub(span.From) < readLag {
					continue
				}
				reason = cmp.Or(reason, s.LastProblem)
			}
			gap := domain.ActivityGap{
				AccountID: s.AccountID, CredentialID: s.CredentialID, ExchangeID: s.ExchangeID, Reason: reason,
				From: span.From.UTC().Truncate(time.Minute), To: span.To.UTC().Truncate(time.Minute),
			}
			k := key{s.AccountID, s.CredentialID, s.ExchangeID, reason, gap.From.Unix(), gap.To.Unix()}
			i, ok := found[k]
			if !ok {
				i = len(out)
				found[k], out = i, append(out, gap)
			}
			out[i].Sources = append(out[i].Sources, s.Kind)
		}
	}
	return out
}
