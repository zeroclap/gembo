// Package episode is the rule by which something that goes on is told once for
// each reason of it, and can be told again only after it has stayed over for a
// while, so that one that moves around its threshold is not told again and again.
package episode

import (
	"slices"
	"time"
)

// Episode is what is remembered of one thing that is watched. The zero value of
// R means that nothing stands in the way.
type Episode[R comparable] struct {
	// Reason is why nothing could be done the last time it was due, and Since
	// when it began.
	Reason R
	Since  *time.Time
	// Told are the reasons told of in this episode.
	Told []R
	// ClearSince is since when it has not been due.
	ClearSince *time.Time
}

// Rule is how an episode is told.
type Rule[R comparable] struct {
	// ClearFor is how long it has to stay not due before the episode ends.
	ClearFor time.Duration
	// Graced is a reason that is told only once it has lasted Grace, so that one
	// missed read is not.
	Graced R
	Grace  time.Duration
}

// Step is what is remembered after it was seen at now, due or not, with block
// standing in the way, and whether block is to be told. e is not changed.
func (r Rule[R]) Step(e Episode[R], due bool, block R, now time.Time) (Episode[R], bool) {
	var none R
	e.Told = slices.Clone(e.Told)
	if !due {
		e.Reason, e.Since = none, nil
		if len(e.Told) == 0 {
			e.ClearSince = nil
			return e, false
		}
		if e.ClearSince == nil {
			e.ClearSince = &now
		} else if now.Sub(*e.ClearSince) >= r.ClearFor {
			e.Told, e.ClearSince = nil, nil
		}
		return e, false
	}
	e.ClearSince = nil
	if block == none {
		e.Reason, e.Since = none, nil
		return e, false
	}
	if e.Reason != block || e.Since == nil {
		e.Reason, e.Since = block, &now
	}
	if slices.Contains(e.Told, block) || (block == r.Graced && now.Sub(*e.Since) < r.Grace) {
		return e, false
	}
	e.Told = append(e.Told, block)
	return e, true
}

// Changed reports whether b differs from a, and so has to be stored.
func Changed[R comparable](a, b Episode[R]) bool {
	same := func(x, y *time.Time) bool {
		return (x == nil && y == nil) || (x != nil && y != nil && x.Equal(*y))
	}
	return a.Reason != b.Reason || !slices.Equal(a.Told, b.Told) ||
		!same(a.Since, b.Since) || !same(a.ClearSince, b.ClearSince)
}
