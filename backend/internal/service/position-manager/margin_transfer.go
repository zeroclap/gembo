package positionmanager

// Margin transfers (issue #352). The API stores one and asks for it here. It is
// claimed before it is sent, sent once and never again, and then looked for at
// the venue: a lost reply is "unknown" unless the venue shows the margin. The
// position's row is not rewritten from here, so that a close or a size change
// asked for meanwhile stands, and requests have a lane of their own, so that
// none waits behind an open or a close.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// marginChecks are the waits before each read that looks for a transfer at the
// venue.
var marginChecks = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// WithMarginTransferStore takes margin requests, kept in s.
func WithMarginTransferStore(s store.MarginTransferStore) Option {
	return func(t *Trader) { t.margins = s }
}

// runMarginLane takes margin requests from their channels and, beside them,
// ends the transfers the last run left unfinished.
func (t *Trader) runMarginLane(ctx context.Context) error {
	// Listed before subscribing: one asked for from here on arrives as a request,
	// and one published before the subscription reaches nobody, which the API
	// records as not sent.
	left := t.unfinishedTransfers(ctx)
	pubsub := t.redis.PSubscribe(ctx, rediskey.UserPositionMarginPattern())
	defer func() { _ = pubsub.Close() }()

	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		t.resolveMarginTransfers(context.WithoutCancel(ctx), left)
	}()
	return t.serveMargin(ctx, pubsub.Channel())
}

// serveMargin carries out margin requests as they arrive, each on its own
// goroutine, and waits for those under way before it returns.
func (t *Trader) serveMargin(ctx context.Context, ch <-chan *goredis.Message) error {
	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			userID := rediskey.UserIDFromChannel(msg.Channel)
			var sig domain.PositionMarginSignal
			if err := json.Unmarshal([]byte(msg.Payload), &sig); err != nil || userID == "" {
				t.logger.Warn("received invalid margin signal", "channel", msg.Channel, "error", err)
				continue
			}
			t.logger.Info("received margin signal", "position_id", sig.PositionID, "transfer_id", sig.TransferID)
			wg.Add(1)
			go func() {
				defer wg.Done()
				// A transfer that was sent is looked for and recorded even
				// while the process is stopping.
				if err := t.executeMargin(context.WithoutCancel(ctx), userID, sig); err != nil {
					t.logUnfinished(ctx, "execute margin transfer failed", sig.PositionID, err)
				}
			}()
		}
	}
}

// lockAccount serialises the transfers of one account, so that each is looked
// for without another changing the account at the same time.
func (t *Trader) lockAccount(credentialID string) (unlock func()) {
	mu := t.accountLock(credentialID)
	mu.Lock()
	return mu.Unlock
}

// tryLockAccount takes the account's lock when nothing holds it.
func (t *Trader) tryLockAccount(credentialID string) (unlock func(), ok bool) {
	mu := t.accountLock(credentialID)
	if !mu.TryLock() {
		return nil, false
	}
	return mu.Unlock, true
}

func (t *Trader) accountLock(credentialID string) *sync.Mutex {
	m, _ := t.accountLocks.LoadOrStore(credentialID, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// marginExchange is the client of a leg that transfers go through. It is not the
// one orders go through, which an open may be using at the same time.
func (t *Trader) marginExchange(ctx context.Context, p *domain.Position, leg string) (base.PrivateExchange, error) {
	return t.legExchange(ctx, p, leg, t.marginClients, t.guard)
}

// lockTransfer reads a transfer under its account's lock, so that it is as the
// last one to hold the lock left it. unlock is nil when there is no transfer.
func (t *Trader) lockTransfer(ctx context.Context, userID, id string) (m *domain.MarginTransfer, unlock func(), err error) {
	read := func() (*domain.MarginTransfer, error) {
		m, err := t.margins.GetMarginTransfer(ctx, userID, id)
		if err != nil {
			return nil, fmt.Errorf("read margin transfer %s: %w", id, err)
		}
		if m == nil {
			return nil, fmt.Errorf("margin transfer %s not found", id)
		}
		return m, nil
	}
	if m, err = read(); err != nil {
		return nil, nil, err
	}
	unlock = t.lockAccount(m.CredentialID)
	if m, err = read(); err != nil {
		unlock()
		return nil, nil, err
	}
	return m, unlock, nil
}

// executeMargin carries out a stored margin transfer that nothing has sent yet.
// The guard lets margin be added and refuses to remove it.
func (t *Trader) executeMargin(ctx context.Context, userID string, sig domain.PositionMarginSignal) error {
	if t.margins == nil {
		return errors.New("margin transfers have no store")
	}
	m, unlock, err := t.lockTransfer(ctx, userID, sig.TransferID)
	if err != nil {
		return err
	}
	defer unlock()
	// Sent already, or ended: a request is carried out once.
	if m.State != domain.MarginTransferRequested {
		return nil
	}

	ctx = orderguard.WithPath(ctx, orderguard.PathOperator)
	p, err := t.store.GetPosition(ctx, userID, m.PositionID)
	if err == nil && p == nil {
		err = errors.New("the position is not there")
	}
	if err != nil {
		return t.endMargin(ctx, nil, m, domain.MarginTransferFailed, domain.MarginNotSentPrefix+"read the position: "+err.Error())
	}
	notSent := func(why string) error {
		return t.endMargin(ctx, p, m, domain.MarginTransferFailed, domain.MarginNotSentPrefix+why)
	}
	if p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen {
		return notSent("the position is " + string(p.Status))
	}
	exch, err := t.marginExchange(ctx, p, m.Leg)
	if err != nil {
		return notSent(err.Error())
	}
	contractSize, err := t.marginContractSize(ctx, p, m)
	if err != nil {
		return notSent(err.Error())
	}
	// Without a read from before, nothing could show what became of it.
	before, err := readMargin(ctx, exch, p.Symbol)
	if err != nil {
		return notSent("read the leg before: " + redacted(err))
	}
	if !before.Contracts.IsPositive() {
		return notSent("the venue holds no position on the " + m.Leg + " leg")
	}

	return t.sendTransfer(ctx, exch, p, m, before, contractSize)
}

// sendTransfer claims a stored transfer, sends it once and looks for it at the
// venue. before is the leg as just read. ctx says who sends it, and the caller
// holds the account's lock. Whoever asked for the transfer, it goes this way.
func (t *Trader) sendTransfer(ctx context.Context, exch base.PrivateExchange, p *domain.Position,
	m *domain.MarginTransfer, before *domain.MarginFigures, contractSize decimal.Decimal) error {
	side := domain.PositionSideLong
	if m.Leg == "short" {
		side = domain.PositionSideShort
	}
	now := time.Now().UTC()
	m.Before, m.SentAt = before, &now
	claimed, err := t.margins.StartMarginTransfer(ctx, m)
	if err != nil {
		return fmt.Errorf("claim margin transfer %s: %w", m.ID, err)
	}
	if !claimed {
		return nil
	}

	sendErr := exch.TransferIsolatedMargin(ctx, p.Symbol, side, m.Amount.InexactFloat64())
	if _, refused := orderguard.AsRefusal(sendErr); refused {
		return t.endMargin(ctx, p, m, domain.MarginTransferFailed, domain.MarginNotSentPrefix+sendErr.Error(),
			t.notSent(ctx, p, fmt.Sprintf(domain.MarginTransferNote, m.Amount, m.Leg), domain.RuleOrderGuard, sendErr))
	}
	if sendErr != nil && base.IsRefusal(sendErr) {
		return t.endMargin(ctx, p, m, domain.MarginTransferFailed, redacted(sendErr))
	}

	after, added := t.lookForMargin(ctx, exch, p.Symbol, *m, contractSize)
	m.After = after
	if added {
		return t.endMargin(ctx, p, m, domain.MarginTransferDone, "")
	}
	why := "the venue accepted it, but its position does not show the margin"
	if sendErr != nil {
		why = redacted(sendErr)
	}
	return t.endMargin(ctx, p, m, domain.MarginTransferUnknown, why)
}

// marginContractSize is the contract size of the transfer's leg.
func (t *Trader) marginContractSize(ctx context.Context, p *domain.Position, m *domain.MarginTransfer) (decimal.Decimal, error) {
	if size := legContractSize(p, m.Leg); size.IsPositive() {
		return size, nil
	}
	return t.contractSizeFor(ctx, m.ExchangeID, p.Symbol)
}

// readMargin is what the venue states of the position on symbol now. A venue
// with no position on it gives figures of no contracts.
func readMargin(ctx context.Context, exch base.PrivateExchange, symbol string) (*domain.MarginFigures, error) {
	pos, err := exch.FetchPosition(ctx, symbol)
	if err != nil {
		return nil, err
	}
	f := &domain.MarginFigures{ReadAt: time.Now().UTC()}
	if pos != nil {
		f.Contracts, f.Collateral, f.UnrealizedPnL = pos.Contracts, pos.Collateral, pos.UnrealizedPnL
		f.LiquidationPrice, f.MarkPrice = pos.LiquidationPrice, pos.MarkPrice
	}
	return f, nil
}

// lookForMargin reads the leg until it shows the transfer, or the checks are
// spent. It returns the last read, if any was made.
func (t *Trader) lookForMargin(ctx context.Context, exch base.PrivateExchange, symbol string, m domain.MarginTransfer,
	contractSize decimal.Decimal) (*domain.MarginFigures, bool) {
	waits := t.marginChecks
	if len(waits) == 0 {
		waits = []time.Duration{0}
	}
	var last *domain.MarginFigures
	for _, wait := range waits {
		select {
		case <-ctx.Done():
			return last, false
		case <-time.After(wait):
		}
		after, err := readMargin(ctx, exch, symbol)
		if err != nil {
			t.logger.Warn("read the leg after a margin transfer", "transfer_id", m.ID, "error", redacted(err))
			continue
		}
		last = after
		if m.Before != nil && marginrisk.Added(*m.Before, *after, m.Leg, contractSize, m.Amount) {
			return after, true
		}
	}
	return last, false
}

// endMargin records where a transfer got to, on itself, on its position's error
// message and on the deal. p is nil when the position could not be read.
func (t *Trader) endMargin(ctx context.Context, p *domain.Position, m *domain.MarginTransfer,
	state domain.MarginTransferState, why string, before ...domain.DealEvent) error {
	now := time.Now().UTC()
	m.State, m.Error, m.FinishedAt = state, why, &now

	var events []domain.DealEvent
	if p != nil {
		kind := domain.EventMarginDone
		switch state {
		case domain.MarginTransferFailed:
			kind = domain.EventMarginFailed
		case domain.MarginTransferUnknown:
			kind = domain.EventMarginUnknown
		}
		events = append(before, dealevent.New(p, kind, actorFrom(ctx), domain.MarginEvent{
			TransferID: m.ID, Leg: m.Leg, Amount: m.Amount, Error: why, Unknown: state == domain.MarginTransferUnknown,
			Auto: m.Source == domain.MarginByAutoTopUp,
		}))
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), appendTimeout)
	defer cancel()
	if _, err := t.margins.FinishMarginTransfer(writeCtx, m, events...); err != nil {
		return fmt.Errorf("record margin transfer %s as %s: %w", m.ID, state, err)
	}
	t.redis.Publish(writeCtx, rediskey.UserPositionUpdates(m.UserID), m.PositionID)

	log := t.logger.With("position_id", m.PositionID, "transfer_id", m.ID, "leg", m.Leg, "amount", m.Amount, "state", state)
	if state == domain.MarginTransferDone {
		log.Info("margin transfer made")
		return nil
	}
	log.Warn("margin transfer not made or not known", "error", why)
	return fmt.Errorf("margin transfer %s is %s: %s", m.ID, state, why)
}

func redacted(err error) string { return ccxtutil.RedactURLs(err.Error()) }

// unfinishedTransfers are the transfers that have not ended.
func (t *Trader) unfinishedTransfers(ctx context.Context) []domain.MarginTransfer {
	left, err := t.margins.ListMarginTransfersInFlight(ctx)
	if err != nil {
		t.logger.Error("reconcile: list margin transfers", "error", err)
		return nil
	}
	return left
}

// resolveMarginTransfers ends the transfers the last run left unfinished. One
// that was not claimed was never sent; one that was is looked for and, when the
// venue does not show it, left unknown. Neither is sent.
func (t *Trader) resolveMarginTransfers(ctx context.Context, left []domain.MarginTransfer) {
	for i := range left {
		if err := t.resolveMarginTransfer(orderguard.WithPath(ctx, orderguard.PathReconcile), left[i]); err != nil {
			t.logger.Warn("reconcile: margin transfer", "transfer_id", left[i].ID, "error", err)
		}
	}
}

func (t *Trader) resolveMarginTransfer(ctx context.Context, was domain.MarginTransfer) error {
	m, unlock, err := t.lockTransfer(ctx, was.UserID, was.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if !m.State.InFlight() {
		return nil
	}
	p, err := t.store.GetPosition(ctx, m.UserID, m.PositionID)
	if err != nil {
		return fmt.Errorf("read the position: %w", err)
	}
	if p == nil {
		return errors.New("the position is not there")
	}
	if m.State == domain.MarginTransferRequested {
		return t.endMargin(ctx, p, m, domain.MarginTransferFailed,
			domain.MarginNotSentPrefix+"position-manager restarted before it was sent")
	}
	return t.resolveSentTransfer(ctx, p, m)
}

// resolveSentTransfer looks for a transfer that was being sent.
func (t *Trader) resolveSentTransfer(ctx context.Context, p *domain.Position, m *domain.MarginTransfer) error {
	const why = "position-manager restarted while it was being sent, and the venue does not show the margin"
	exch, err := t.marginExchange(ctx, p, m.Leg)
	if err != nil {
		return t.endMargin(ctx, p, m, domain.MarginTransferUnknown, why+": "+redacted(err))
	}
	contractSize, err := t.marginContractSize(ctx, p, m)
	if err != nil {
		return t.endMargin(ctx, p, m, domain.MarginTransferUnknown, why+": "+err.Error())
	}
	after, added := t.lookForMargin(ctx, exch, p.Symbol, *m, contractSize)
	m.After = after
	if added {
		return t.endMargin(ctx, p, m, domain.MarginTransferDone, "")
	}
	return t.endMargin(ctx, p, m, domain.MarginTransferUnknown, why)
}
