package gembocli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// A position stays closing when position-manager takes a close and does not
// finish it, and the API takes no second one. So how long it has been closing is
// what tells a close under way from a stuck one (issue #97).

const (
	// staleAfterDefault is how long a close may take before it is reported as
	// stuck. position-manager closes one position at a time and gives an order
	// 30s to fill, so a few queued closes still finish inside it.
	staleAfterDefault = 5 * time.Minute

	stuckAdvice = "Check position-manager and both venues. Restarting position-manager retries the close, or puts the position back to open to be closed again."
)

// closingAge is how long a position has been closing, when that can be told.
type closingAge struct {
	d     time.Duration
	known bool
}

// closingFor measures from the position's last write: it is written when it is
// marked closing, and not again until it has moved on. now is the API's clock,
// so that a wrong one on the operator's machine cannot make an old close look
// new.
func closingFor(p domain.Position, now time.Time) closingAge {
	if p.UpdatedAt.IsZero() || now.IsZero() {
		return closingAge{}
	}
	// The database stamps the position and the API the reply, in whole seconds,
	// so a close just asked for can seem to start after it.
	return closingAge{d: max(now.Sub(p.UpdatedAt), 0), known: true}
}

// stale is a close that has taken longer than limit. One of unknown age is stale
// too, so that it is never reported as fine.
func (c closingAge) stale(limit time.Duration) bool { return !c.known || c.d > limit }

func (c closingAge) String() string {
	if !c.known {
		return "unknown"
	}
	return c.d.Truncate(time.Second).String()
}

// seconds is the age for -json, absent when it is unknown.
func (c closingAge) seconds() *int64 {
	if !c.known {
		return nil
	}
	s := int64(c.d / time.Second)
	return &s
}

// describe says the age in words, and that it is over limit when it is.
func (c closingAge) describe(limit time.Duration) string {
	switch {
	case !c.known:
		return "closing for an unknown time"
	case c.stale(limit):
		return fmt.Sprintf("closing for %s, longer than %s", c, limit)
	}
	return fmt.Sprintf("closing for %s", c)
}

// explainRefusedClose adds how long the position has been closing to the API's
// refusal of a second close. It adds nothing when that is not why it refused, or
// the position cannot be read: the refusal then stands as it is.
func (a *app) explainRefusedClose(ctx context.Context, id string, refusal error) error {
	var apiErr *APIError
	if !errors.As(refusal, &apiErr) || apiErr.Status != http.StatusConflict {
		return refusal
	}
	raw, now, err := a.callAt(ctx, http.MethodGet, positionPath(id, ""), nil, nil)
	if err != nil {
		return refusal
	}
	var p domain.Position
	if json.Unmarshal(raw, &p) != nil || p.Status != domain.PositionStatusClosing {
		return refusal
	}
	age := closingFor(p, now)
	next := "Follow it with: gembo positions show " + clean(id)
	if age.stale(staleAfterDefault) {
		next = stuckAdvice
	}
	return fmt.Errorf("%w\nposition %s: %s. %s", refusal, clean(id), age.describe(staleAfterDefault), next)
}
