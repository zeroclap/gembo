package notifier

// Pushing what joins the inbox to the destinations of its user (issue #358).
// The delivery table is the queue: a delivery is claimed, sent outside any
// transaction and recorded. A sender that dies leaves a claim that runs out, so
// the delivery is sent again: delivery is at least once, unlike an order.

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
)

const (
	// sendTimeout is how long one attempt may take, and lease how long it is
	// claimed for: longer, so that no other takes it while it is under way.
	sendTimeout = 10 * time.Second
	lease       = 3 * sendTimeout
	// finishTimeout is how long recording what became of an attempt may take.
	finishTimeout = 5 * time.Second
	// maxInFlight is the most attempts under way at once, one of each
	// destination.
	maxInFlight = 16
	// firstRetry is the wait after a first failed attempt; each following one
	// is longer, up to maxRetry. A delivery is given up after domain.MaxPushAge.
	firstRetry = 5 * time.Second
	maxRetry   = 10 * time.Minute
)

// Sender pushes a notification to one kind of channel. The settings are the
// destination's, opened.
type Sender interface {
	Kind() domain.ChannelKind
	Send(ctx context.Context, settings string, n domain.Notification, minimal bool) domain.SendOutcome
}

// Decrypter opens the settings a destination holds.
type Decrypter interface {
	Decrypt(value string) (string, error)
}

// WithDelivery pushes what joins the inbox with senders, opening each
// destination's settings with cipher. Without it nothing is sent.
func WithDelivery(cipher Decrypter, senders ...Sender) Option {
	return func(s *Service) {
		s.cipher = cipher
		for _, sender := range senders {
			s.senders[sender.Kind()] = sender
		}
	}
}

// WithRetry sets the wait after a first failed attempt and the longest one, for
// tests.
func WithRetry(first, max time.Duration) Option {
	return func(s *Service) { s.firstRetry, s.maxRetry = first, max }
}

// deliver sends what is due until ctx ends, then waits for what is under way.
func (s *Service) deliver(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	done := make(chan struct{})
	inFlight := 0
	for {
		if ctx.Err() == nil && inFlight < maxInFlight {
			claimed, err := s.store.ClaimDeliveries(ctx, lease, maxInFlight-inFlight)
			if err != nil {
				s.fault(ctx, "claim", "nothing can be sent", "error", err)
			}
			for _, c := range claimed {
				inFlight++
				go func() {
					defer func() { done <- struct{}{} }()
					s.attempt(ctx, c)
				}()
			}
		}
		select {
		case <-ctx.Done():
			for ; inFlight > 0; inFlight-- {
				<-done
			}
			return
		case <-ticker.C:
		case <-s.wake:
		case <-done:
			// The destination is free: its next one goes at once.
			inFlight--
		}
	}
}

// attempt sends one claimed delivery and records what became of it. A stop does
// not cut it short: it is recorded, and left to be sent again when the process
// is killed before that.
func (s *Service) attempt(ctx context.Context, c domain.ClaimedDelivery) {
	outcome := s.send(context.WithoutCancel(ctx), c)
	result := s.result(c, outcome)

	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	applied, err := s.store.FinishDelivery(finishCtx, c, result)
	d, n := c.Destination, c.Notification
	log := s.log.With("destination_id", d.ID, "kind", d.Kind, "notification_id", n.ID, "topic", n.Topic, "attempt", c.Attempts)
	switch {
	case err != nil:
		s.fault(ctx, "finish", "a delivery was not recorded; it is sent again", "destination_id", d.ID, "error", err)
	case !applied:
		log.Info("a delivery was given up while it was sent")
	case result.State == domain.DeliveryDelivered:
		log.Info("notification delivered", "lag", s.now().Sub(n.OccurredAt).Round(time.Millisecond).String())
	case result.Gone:
		log.Warn("channel switched off: the receiver is gone", "error", result.Error)
	case result.State == domain.DeliveryFailed:
		log.Warn("notification not delivered, and not tried again", "error", result.Error)
	default:
		// A receiver that is down fails every retry: one line a minute for it.
		s.fault(ctx, "send:"+d.ID, "notification not delivered, will be tried again",
			"destination_id", d.ID, "attempt", c.Attempts, "retry_in", result.RetryIn.String(), "error", result.Error)
	}
}

// send makes one attempt. What keeps it from being made at all is tried again,
// since a release or a setting put right mends it.
func (s *Service) send(ctx context.Context, c domain.ClaimedDelivery) domain.SendOutcome {
	d := c.Destination
	sender := s.senders[d.Kind]
	if sender == nil {
		return domain.SendOutcome{Result: domain.SendRetry, Error: "this notifier cannot send to a " + string(d.Kind) + " channel"}
	}
	settings, err := s.cipher.Decrypt(d.Settings)
	if err != nil {
		return domain.SendOutcome{Result: domain.SendRetry,
			Error: "the channel's settings cannot be decrypted: was the notifications key changed?"}
	}
	ctx, cancel := context.WithTimeout(ctx, s.sendTimeout)
	defer cancel()
	return sender.Send(ctx, settings, c.Notification, d.Minimal)
}

// result is what to record of an attempt.
func (s *Service) result(c domain.ClaimedDelivery, o domain.SendOutcome) domain.DeliveryResult {
	switch o.Result {
	case domain.SendDelivered:
		return domain.DeliveryResult{State: domain.DeliveryDelivered}
	case domain.SendRefused:
		return domain.DeliveryResult{State: domain.DeliveryFailed, Error: o.Error}
	case domain.SendGone:
		result := domain.DeliveryResult{State: domain.DeliveryFailed, Error: o.Error, Gone: true}
		announce := notify.ChannelDisabled(c.Destination, s.now())
		if err := notify.Prepare(&announce); err != nil {
			slog.Error("the switched-off channel is not announced", "destination_id", c.Destination.ID, "error", err)
		} else {
			result.Announce = &announce
		}
		return result
	}
	result := domain.DeliveryResult{State: domain.DeliveryPending, Error: o.Error, HoldFor: o.RetryAfter}
	switch {
	case c.Notification.Topic == domain.TopicChannelTest:
		// A test answers the one who asked, so it is tried once.
		result.State = domain.DeliveryFailed
	case c.Age >= domain.MaxPushAge:
		result.State, result.Error = domain.DeliveryFailed, "given up after "+domain.MaxPushAge.String()+": "+o.Error
	default:
		result.RetryIn = max(s.backoff(c.Attempts), o.RetryAfter)
	}
	return result
}

// backoff is the wait after the given number of attempts.
func (s *Service) backoff(attempts int) time.Duration {
	wait := float64(s.firstRetry) * math.Pow(math.Phi, float64(max(attempts, 1)-1))
	if wait >= float64(s.maxRetry) {
		return s.maxRetry
	}
	return time.Duration(wait)
}
