package moves

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
)

// How a move that Gembo sends changes. wallet-manager makes these changes as it
// sends, and the api as the user asks, both under the user's lock.

// ApprovalLife is how long a confirmation lasts: after it nothing more of the
// move is sent until it is confirmed again.
const ApprovalLife = 15 * time.Minute

// Reasons of a move that waits or stopped, beyond the rules of the transfer
// guard.
const (
	ReasonApprovalExpired = "approval_expired"
	ReasonNoKey           = "no_transfer_key"
	ReasonBusy            = "account_busy"
	ReasonInFlight        = "another_move_in_flight"
	ReasonShared          = "account_shared"
	ReasonNotCovered      = "not_covered"
	ReasonAccountGone     = "account_gone"
	ReasonNotAllowed      = "not_allowed"
	ReasonSubAccount      = "no_such_sub_account"
	ReasonVenueRefused    = "venue_refused"
	ReasonVenueFailed     = "venue_failed"
	ReasonNotSent         = "nothing_sent"
	ReasonUnknown         = "outcome_unknown"
	ReasonUnread          = "venue_not_read"
	ReasonByUser          = "stopped_by_user"
	ReasonOperator        = "operator_says_not_sent"
	ReasonNotListed       = "venue_lists_no_such_move"
)

// Proof of a step that arrived.
const (
	ProofVenue    = domain.ProofVenue
	ProofOperator = domain.ProofOperator
)

// ErrState is a change that a move's state does not allow.
var ErrState = errors.New("the move does not allow that now")

func stateError(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrState}, args...)...)
}

// Approve confirms a move until now and ApprovalLife.
func Approve(t *domain.Transfer, now time.Time) {
	until := now.Add(ApprovalLife)
	t.Send.State, t.Send.Reason = domain.SendApproved, ""
	t.Send.ApprovedAt, t.Send.ApprovedUntil = &now, &until
	t.Send.Event(now, 0, domain.SendEventApproved, "")
	t.ExpiresAt, t.UpdatedAt = until, now
}

// Step is step n of a move, or nil.
func Step(t *domain.Transfer, n int) *domain.SendStep {
	for i := range t.Send.Steps {
		if t.Send.Steps[i].N == n {
			return &t.Send.Steps[i]
		}
	}
	return nil
}

// Next is the step to send now: the first that has not arrived, when it is
// planned. nil when there is none, or a step before it is still on its way.
func Next(t domain.Transfer) *domain.SendStep {
	if t.Send == nil {
		return nil
	}
	for i, s := range t.Send.Steps {
		switch s.State {
		case domain.SendCredited:
			continue
		case domain.SendPlanned:
			return &t.Send.Steps[i]
		}
		return nil
	}
	return nil
}

// InFlight says whether a step of the move may have left and has not arrived.
func InFlight(t domain.Transfer) bool {
	return t.Send != nil && slices.ContainsFunc(t.Send.Steps, func(s domain.SendStep) bool { return s.State.InFlight() })
}

// Moved says whether any of the money has left where it started, or may have.
func Moved(t domain.Transfer) bool {
	return t.Send != nil && slices.ContainsFunc(t.Send.Steps, func(s domain.SendStep) bool {
		return s.State == domain.SendCredited || s.State.InFlight()
	})
}

// Outcome is what became of a step: the venue's answer, a lookup's, or the
// operator's word.
type Outcome struct {
	State   domain.SendStepState
	VenueID string
	Reason  string
	Detail  string // a venue's error, redacted by whoever sets it
	Proof   string // of a credited step, ProofVenue when empty
}

// Apply puts an outcome on step n. A step that arrived stays so.
func Apply(t *domain.Transfer, n int, o Outcome, now time.Time) {
	s := Step(t, n)
	if s == nil || s.State == domain.SendCredited || s.State == o.State && (o.VenueID == "" || o.VenueID == s.VenueID) {
		return
	}
	before := s.State
	s.State, s.Reason = o.State, o.Reason
	if o.VenueID != "" {
		s.VenueID = o.VenueID
	}
	if o.State != domain.SendFailed && s.SentAt == nil {
		at := now
		s.SentAt = &at
	}
	switch o.State {
	case domain.SendCredited:
		at := now
		s.CreditedAt, s.Proof = &at, o.Proof
		if s.Proof == "" {
			s.Proof = ProofVenue
		}
		t.Send.Event(now, n, domain.SendEventCredited, o.Detail)
	case domain.SendSubmitted:
		t.Send.Event(now, n, domain.SendEventSent, o.Detail)
	case domain.SendFailed:
		t.Send.Event(now, n, domain.SendEventFailed, o.Detail)
		Stop(t, o.Reason, now)
		t.Send.Notes = append(t.Send.Notes, notify.MoveFailed(*t, n))
	case domain.SendUnknown:
		t.Send.Event(now, n, domain.SendEventUnknown, o.Detail)
		if before != domain.SendUnknown {
			t.Send.Notes = append(t.Send.Notes, notify.MoveUnknown(*t, n))
		}
	}
	settle(t, now)
}

// settle says what the steps make of the transfer.
func settle(t *domain.Transfer, now time.Time) {
	t.UpdatedAt = now
	planSteps(t)
	done := len(t.Send.Steps) > 0
	left := false
	for _, s := range t.Send.Steps {
		done = done && s.State == domain.SendCredited
		left = left || s.State == domain.SendCredited || s.State.InFlight()
	}
	if !left {
		t.SentAt = nil
		if t.Status == domain.TransferSent {
			t.Status = domain.TransferWaiting
		}
		return
	}
	if t.Status == domain.TransferWaiting {
		t.Status = domain.TransferSent
	}
	if t.SentAt == nil {
		at := now
		t.SentAt = &at
	}
	if done {
		at := now
		t.Status, t.CreditedAt = domain.TransferCredited, &at
		t.Arrived = decimalOf(t.Amount)
		// A venue charges nothing for a move inside itself.
		t.ActualFee = decimalOf(decimal.Zero)
		t.Proof = ProofVenue
		for _, s := range t.Send.Steps {
			if s.Proof == ProofOperator {
				t.Proof = ProofOperator
			}
		}
		if t.Send.State != domain.SendDone {
			t.Send.State, t.Send.Reason = domain.SendDone, ""
			t.Send.Event(now, 0, domain.SendEventDone, "")
			t.Send.Notes = append(t.Send.Notes, notify.MoveDone(*t))
		}
	}
}

// planSteps says of each step of the plan where its call is.
func planSteps(t *domain.Transfer) {
	for i := range t.Steps {
		step := &t.Steps[i]
		call := Step(t, step.N)
		if call == nil {
			continue
		}
		step.Status, step.SentAt, step.CreditedAt = domain.StepPlanned, nil, nil
		switch {
		case call.State == domain.SendCredited:
			step.Status, step.SentAt, step.CreditedAt = domain.StepCredited, call.SentAt, call.CreditedAt
		case call.State.InFlight():
			step.Status, step.SentAt = domain.StepSent, call.SentAt
		}
	}
}

// Stop sends nothing more of a move until it is confirmed again.
func Stop(t *domain.Transfer, reason string, now time.Time) {
	if t.Send.State == domain.SendStopped && t.Send.Reason == reason || t.Send.State == domain.SendDone ||
		t.Send.State == domain.SendCancelled {
		return
	}
	t.Send.State, t.Send.Reason = domain.SendStopped, reason
	t.Send.Event(now, 0, domain.SendEventStopped, reason)
	t.UpdatedAt = now
}

// Wait records why a move that stays approved is not sent for now.
func Wait(t *domain.Transfer, reason string, now time.Time) bool {
	if t.Send.Reason == reason {
		return false
	}
	t.Send.Reason, t.UpdatedAt = reason, now
	return true
}

// Resumable returns why a move cannot be confirmed again, or nil: it has to be
// open, with nothing of it on its way.
func Resumable(t domain.Transfer) error {
	switch {
	case t.Send == nil:
		return stateError("Gembo does not send this transfer")
	case t.Send.State == domain.SendDone || t.Send.State == domain.SendCancelled || !t.Status.Open():
		return stateError("it is %s", t.Status)
	case InFlight(t):
		return stateError("a step of it may still be on its way: wait for it, or say what became of it (gembo transfers resolve)")
	}
	return nil
}

// Resume makes the steps that have not arrived ready to be sent again: a failed
// one is another call, with an id of its own.
func Resume(t *domain.Transfer) {
	for i := range t.Send.Steps {
		s := &t.Send.Steps[i]
		if s.State == domain.SendFailed {
			s.State, s.Reason, s.ClientID, s.VenueID, s.SentAt, s.ClaimedAt = domain.SendPlanned, "", "", "", nil, nil
		}
	}
}

// Cancel ends a move that has nothing on its way.
func Cancel(t *domain.Transfer, now time.Time) error {
	switch {
	case t.Send == nil:
		return stateError("Gembo does not send this transfer")
	case !t.Status.Open():
		return stateError("it is %s", t.Status)
	case InFlight(*t):
		return stateError("a step of it may still be on its way: wait for it, or say what became of it (gembo transfers resolve)")
	}
	t.Send.State, t.Send.Reason = domain.SendCancelled, ""
	t.Send.Event(now, 0, domain.SendEventCancelled, "")
	t.Status, t.UpdatedAt = domain.TransferCancelled, now
	return nil
}

// Resolve is the operator's word on a step whose outcome is not known. A step
// that was sent has arrived; one that was not is planned again, with the same id,
// and the move waits to be confirmed. Nothing is sent by this.
func Resolve(t *domain.Transfer, n int, sent bool, now time.Time) error {
	if t.Send == nil {
		return stateError("Gembo does not send this transfer")
	}
	s := Step(t, n)
	if s == nil || s.State != domain.SendUnknown {
		return stateError("step %d is not one whose outcome is unknown", n)
	}
	t.Send.Event(now, n, domain.SendEventResolved, map[bool]string{true: "the operator says it was made", false: "the operator says it was not made"}[sent])
	if sent {
		Apply(t, n, Outcome{State: domain.SendCredited, Proof: ProofOperator}, now)
		if t.Send.State != domain.SendDone {
			Stop(t, ReasonByUser, now)
		}
		return nil
	}
	s.State, s.Reason, s.SentAt, s.ClaimedAt = domain.SendPlanned, "", nil, nil
	Stop(t, ReasonOperator, now)
	settle(t, now)
	return nil
}
