// Package walletmanager sends the moves of money that users confirmed (issue
// #384, phase 3 of #344). It is the one process that moves money, and the one
// that can open a transfer key.
//
// The database is its queue. Every 1 s it takes the users with a move to send or
// a step whose outcome is not in, and for each, one at a time and never two of
// one user at once:
//
//  1. asks the venue what became of every step that may have left and has not
//     arrived. Nothing is ever sent a second time because of what was not heard:
//     a step whose outcome the venue does not tell stays unknown until the
//     operator says what became of it;
//  2. sends the next step of each approved move, oldest move first. Before it, it
//     checks the transfer guard, the kill switch, the user's pause, that nothing
//     is being done on the account, that the key is there, that a sub-account
//     named by the master's key is one of it, and, for money that leaves a
//     trading wallet, that the account keeps what it needs. Then the step is
//     claimed under the user's lock, with the caps, and only then sent, once.
//
// A process that stops between the claim and the answer finds the step claimed:
// it is looked up, and unknown if the venue does not tell.
package walletmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/moves"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
	"github.com/zeroclap/gembo/internal/pkg/transferkey"
	"github.com/zeroclap/gembo/internal/store"
)

// Store is what wallet-manager reads and writes.
type Store interface {
	store.MoveStore
	moves.NeedSource
	ListTransfers(ctx context.Context, userID string) ([]domain.Transfer, error)
	ChangeTransfers(ctx context.Context, userID string,
		change func([]domain.Transfer) ([]domain.Transfer, error)) ([]domain.Transfer, error)
	ListVenueAccounts(ctx context.Context, userID string) ([]domain.VenueAccount, error)
	KillSwitch(ctx context.Context) (domain.KillSwitch, error)
	GetUserByID(ctx context.Context, id string) (*domain.User, error)
}

// Venues builds what talks to a venue with a transfer key.
type Venues interface {
	Mover(key domain.CredentialKey, guard *transferguard.Guard) (base.InternalMover, error)
	Reader(key domain.CredentialKey) (base.AccountReader, error)
}

// Opener opens a sealed transfer key.
type Opener interface {
	Open(b transferkey.Binding, sealed []byte) (transferkey.Secrets, error)
}

const (
	tickInterval    = time.Second
	publishInterval = 15 * time.Second
	// callTimeout bounds a call that moves money, which a shutdown does not
	// cancel: a call cut off is one whose outcome is not known.
	callTimeout = 30 * time.Second
	// claimGrace is how long a step another run claimed is left alone, since its
	// call may still be under way.
	claimGrace = time.Minute
	// listGrace is how long a move a venue took may be missing from its list.
	listGrace = time.Minute
	// Lookups of a step: often while it is new, then seldom, and none after
	// giveUp: what is unknown by then is the operator's to tell.
	lookupSoon   = 2 * time.Second
	lookupLater  = 30 * time.Second
	soonFor      = 5 * time.Minute
	giveUp       = 24 * time.Hour
	usersAtOnce  = 4
	callsASecond = 5 // of one key
)

// Manager sends moves.
type Manager struct {
	store  Store
	opener Opener
	venues Venues
	guard  *transferguard.Guard
	log    *slog.Logger
	now    func() time.Time

	mu       sync.Mutex
	working  map[string]bool      // users being worked on
	lookupAt map[string]time.Time // by step id, when to ask next
	pacers   map[string]*pacer.Pacer
}

// Option configures a Manager.
type Option func(*Manager)

// WithClock sets the time, for tests.
func WithClock(now func() time.Time) Option { return func(m *Manager) { m.now = now } }

// New returns a manager that sends through guard.
func New(s Store, opener Opener, venues Venues, guard *transferguard.Guard, log *slog.Logger, opts ...Option) *Manager {
	m := &Manager{
		store: s, opener: opener, venues: venues, guard: guard, log: log, now: time.Now,
		working: map[string]bool{}, lookupAt: map[string]time.Time{}, pacers: map[string]*pacer.Pacer{},
	}
	for _, o := range opts {
		o(m)
	}
	return m
}

// Run works until ctx ends, and then lets what is under way finish.
func (m *Manager) Run(ctx context.Context) error {
	if err := m.Publish(ctx); err != nil {
		return err
	}
	tick := time.NewTicker(tickInterval)
	defer tick.Stop()
	publish := time.NewTicker(publishInterval)
	defer publish.Stop()
	var g errgroup.Group
	slots := make(chan struct{}, usersAtOnce)
	for {
		select {
		case <-ctx.Done():
			return g.Wait()
		case <-publish.C:
			if err := m.Publish(ctx); err != nil {
				m.log.Warn("publish the guard's settings", "error", err)
			}
		case <-tick.C:
			users, err := m.store.UsersWithMovesToSend(ctx)
			if err != nil {
				m.log.Warn("list the moves to send", "error", err)
				continue
			}
			for _, userID := range users {
				if !m.take(userID) {
					continue
				}
				select {
				case slots <- struct{}{}:
				default: // the next tick
					m.release(userID)
					continue
				}
				g.Go(func() error {
					defer func() { <-slots; m.release(userID) }()
					if err := m.Advance(ctx, userID); err != nil && ctx.Err() == nil {
						m.log.Warn("advance a user's moves", "user", userID, "error", err)
					}
					return nil
				})
			}
		}
	}
}

// Publish stores what the guard enforces, for the api to show.
func (m *Manager) Publish(ctx context.Context) error {
	settings, err := json.Marshal(m.guard.Settings())
	if err != nil {
		return err
	}
	return m.store.SaveWalletManager(ctx, settings)
}

func (m *Manager) take(userID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.working[userID] {
		return false
	}
	m.working[userID] = true
	return true
}

func (m *Manager) release(userID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.working, userID)
}

// Advance does one pass over a user's moves.
func (m *Manager) Advance(ctx context.Context, userID string) error {
	transfers, err := m.store.ListTransfers(ctx, userID)
	if err != nil {
		return fmt.Errorf("list transfers: %w", err)
	}
	slices.SortStableFunc(transfers, func(a, b domain.Transfer) int { return a.CreatedAt.Compare(b.CreatedAt) })
	u, err := m.user(ctx, userID)
	if err != nil {
		return err
	}
	var failed []error
	for _, t := range transfers {
		if t.Send == nil {
			continue
		}
		for _, s := range t.Send.Steps {
			if s.State.InFlight() && m.due(s) {
				failed = append(failed, m.lookUp(ctx, u, transfers, t, s))
			}
		}
	}
	for _, t := range transfers {
		if t.Send == nil || !t.Status.Open() || t.Send.State != domain.SendApproved && t.Send.State != domain.SendSending {
			continue
		}
		for ctx.Err() == nil {
			arrived, err := m.send(ctx, u, t.ID)
			failed = append(failed, err)
			if !arrived {
				break
			}
		}
	}
	return errors.Join(failed...)
}

// userData is what a pass reads of one user.
type userData struct {
	id       string
	accounts map[string]domain.VenueAccount
	keys     map[string]domain.TransferKey // by account id
}

func (m *Manager) user(ctx context.Context, userID string) (userData, error) {
	u := userData{id: userID, accounts: map[string]domain.VenueAccount{}, keys: map[string]domain.TransferKey{}}
	accounts, err := m.store.ListVenueAccounts(ctx, userID)
	if err != nil {
		return u, fmt.Errorf("list accounts: %w", err)
	}
	for _, a := range accounts {
		u.accounts[a.ID] = a
	}
	keys, err := m.store.ListTransferKeys(ctx, userID)
	if err != nil {
		return u, fmt.Errorf("list transfer keys: %w", err)
	}
	for _, k := range keys {
		u.keys[k.AccountID] = k
	}
	return u, nil
}

// errNoKey is a step with no transfer key that opens.
var errNoKey = errors.New("no transfer key opens for the account")

// venueKey opens the transfer key of an account.
func (m *Manager) venueKey(u userData, accountID string) (domain.CredentialKey, error) {
	k, ok := u.keys[accountID]
	if !ok {
		return domain.CredentialKey{}, errNoKey
	}
	secrets, err := m.opener.Open(transferkey.Binding{ID: k.ID, UserID: u.id, AccountID: k.AccountID, ExchangeID: k.ExchangeID}, k.Sealed)
	if err != nil {
		return domain.CredentialKey{}, fmt.Errorf("%w: %w", errNoKey, err)
	}
	return domain.CredentialKey{
		ExchangeID: k.ExchangeID, APIKey: secrets.APIKey, APISecret: secrets.APISecret, Passphrase: secrets.Passphrase,
	}, nil
}

// paced is ctx with the pacer of a key, so that one user's moves do not spend
// what the venue allows another.
func (m *Manager) paced(ctx context.Context, keyID string) context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pacers[keyID]
	if p == nil {
		p = pacer.New(callsASecond, time.Second)
		m.pacers[keyID] = p
	}
	return pacer.With(ctx, p)
}

func (m *Manager) ends(u userData, s domain.SendStep) (moves.Ends, bool) {
	from, ok := u.accounts[s.FromAccountID]
	to, ok2 := u.accounts[s.ToAccountID]
	return moves.Ends{From: from, To: to}, ok && ok2
}

// hold records why a move that stays approved is not sent for now.
func (m *Manager) hold(ctx context.Context, userID, transferID, reason string) error {
	return m.change(ctx, userID, transferID, func(t *domain.Transfer, _ []domain.Transfer) bool {
		return sendable(*t) && moves.Wait(t, reason, m.now().UTC())
	})
}

// stop sends nothing more of a move until it is confirmed again, and tells the
// user.
func (m *Manager) stop(ctx context.Context, userID, transferID, reason, detail string) error {
	m.log.Info("move stopped", "user", userID, "transfer", transferID, "reason", reason)
	return m.change(ctx, userID, transferID, func(t *domain.Transfer, _ []domain.Transfer) bool {
		if !sendable(*t) {
			return false
		}
		now := m.now().UTC()
		moves.Stop(t, reason, now)
		if detail != "" {
			t.Send.Events[len(t.Send.Events)-1].Detail = reason + ": " + detail
		}
		t.Send.Notes = append(t.Send.Notes, notify.MoveStopped(*t, reason))
		return true
	})
}

func sendable(t domain.Transfer) bool {
	return t.Status.Open() && t.Send != nil && (t.Send.State == domain.SendApproved || t.Send.State == domain.SendSending)
}

// change changes one transfer under the user's lock; edit says whether it did.
func (m *Manager) change(ctx context.Context, userID, transferID string,
	edit func(t *domain.Transfer, all []domain.Transfer) bool) error {
	_, err := m.store.ChangeTransfers(ctx, userID, func(all []domain.Transfer) ([]domain.Transfer, error) {
		for i := range all {
			if all[i].ID == transferID && all[i].Send != nil && edit(&all[i], all) {
				return []domain.Transfer{all[i]}, nil
			}
		}
		return nil, nil
	})
	return err
}

func (m *Manager) transfer(ctx context.Context, userID, id string) (*domain.Transfer, []domain.Transfer, error) {
	all, err := m.store.ListTransfers(ctx, userID)
	if err != nil {
		return nil, nil, fmt.Errorf("list transfers: %w", err)
	}
	for i := range all {
		if all[i].ID == id {
			return &all[i], all, nil
		}
	}
	return nil, all, nil
}

// send sends the next step of a move, when everything allows it. It says whether
// the step arrived at once, so that the one after it can follow.
func (m *Manager) send(ctx context.Context, u userData, transferID string) (bool, error) {
	t, _, err := m.transfer(ctx, u.id, transferID)
	if err != nil || t == nil || !sendable(*t) {
		return false, err
	}
	step := moves.Next(*t)
	if step == nil {
		return false, nil
	}
	now := m.now().UTC()
	if t.Send.ApprovedUntil == nil || !now.Before(*t.Send.ApprovedUntil) {
		return false, m.stop(ctx, u.id, t.ID, moves.ReasonApprovalExpired, "")
	}
	// The operator may have taken the right away since the move was confirmed.
	owner, err := m.store.GetUserByID(ctx, u.id)
	if err != nil {
		return false, fmt.Errorf("read the user: %w", err)
	}
	if owner == nil || !owner.CanMoveFunds {
		return false, m.stop(ctx, u.id, t.ID, moves.ReasonNotAllowed, "")
	}
	killSwitch, err := m.store.KillSwitch(ctx)
	if err != nil {
		return false, fmt.Errorf("read the kill switch: %w", err)
	}
	paused, err := m.store.TransferPause(ctx, u.id)
	if err != nil {
		return false, err
	}
	settings := m.guard.Settings()
	if no := settings.Halted(paused != nil, killSwitch.Halted); no != nil {
		if no.Rule == transferguard.RuleKillSwitch || no.Rule == transferguard.RulePaused {
			return false, m.hold(ctx, u.id, t.ID, string(no.Rule))
		}
		return false, m.stop(ctx, u.id, t.ID, string(no.Rule), "")
	}
	ends, ok := m.ends(u, *step)
	if !ok {
		return false, m.stop(ctx, u.id, t.ID, moves.ReasonAccountGone, "an account of the step is not there any more")
	}
	// Another user's positions on the account would not be in what it needs.
	shared, err := m.store.AccountShared(ctx, u.id, step.FromAccountID)
	if err != nil {
		return false, err
	}
	if shared {
		return false, m.stop(ctx, u.id, t.ID, moves.ReasonShared, "")
	}
	busy, err := m.store.AccountsBusy(ctx, u.id)
	if err != nil {
		return false, err
	}
	if busy[step.FromAccountID] != "" {
		return false, m.hold(ctx, u.id, t.ID, moves.ReasonBusy)
	}
	key, err := m.venueKey(u, step.KeyAccountID)
	if err != nil {
		m.log.Warn("no transfer key for a step", "user", u.id, "transfer", t.ID, "error", err)
		return false, m.stop(ctx, u.id, t.ID, moves.ReasonNoKey, "")
	}
	mover, err := m.venues.Mover(key, m.guard)
	if err != nil {
		return false, m.stop(ctx, u.id, t.ID, moves.ReasonNoKey, base.ReadProblem(err))
	}
	ctx = m.paced(ctx, u.keys[step.KeyAccountID].ID)
	call := moves.Call(*step, t.Coin, ends)
	// A sub-account the master's key names is checked to be one of its own.
	if step.Kind == domain.TransferStepAccount && call.ByMaster {
		sub, name := ends.From, &call.FromName
		if call.FromMaster {
			sub, name = ends.To, &call.ToName
		}
		found, err := mover.SubAccount(ctx, sub.VenueUID, sub.VenueName)
		switch {
		case errors.Is(err, base.ErrNoSubAccount):
			return false, m.stop(ctx, u.id, t.ID, moves.ReasonSubAccount, base.ReadProblem(err))
		case err != nil:
			m.log.Warn("read the sub-accounts", "user", u.id, "transfer", t.ID, "error", base.ReadProblem(err))
			return false, m.hold(ctx, u.id, t.ID, moves.ReasonUnread)
		}
		if found != "" {
			*name = found
		}
	}
	// Money leaves a trading wallet only by the account's own key, which reads it.
	if step.FromWallet == domain.WalletTrading {
		if step.KeyAccountID != step.FromAccountID {
			return false, m.stop(ctx, u.id, t.ID, moves.ReasonNotCovered, "")
		}
		if err := m.cover(ctx, u, key, ends.From, *t, *step); errors.Is(err, moves.ErrUnread) {
			return false, m.hold(ctx, u.id, t.ID, moves.ReasonUnread)
		} else if err != nil {
			return false, m.stop(ctx, u.id, t.ID, moves.ReasonNotCovered, err.Error())
		}
	}
	if settings.Mode != transferguard.ModeLive {
		return false, m.stop(ctx, u.id, t.ID, string(transferguard.RuleDryRun), "")
	}

	claimed, err := m.claim(ctx, u.id, t.ID, step.N)
	if err != nil || claimed == nil {
		return false, err
	}
	call.ClientID, call.SentAt = claimed.ClientID, *claimed.ClaimedAt
	// A shutdown does not cut a call that moves money off.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
	defer cancel()
	approved, err := m.guard.Approve(sendCtx, call)
	var receipt domain.MoveReceipt
	if err == nil {
		receipt, err = mover.Move(approved, call)
	}
	outcome := m.outcome(sendCtx, mover, call, claimed.Attempts, receipt, err)
	m.log.Info("step sent", "user", u.id, "transfer", t.ID, "step", step.N, "exchange", step.ExchangeID,
		"state", outcome.State, "reason", outcome.Reason)
	m.schedule(claimed.ID)
	return outcome.State == domain.SendCredited, m.record(sendCtx, u.id, t.ID, step.N, outcome)
}

// cover reads the trading wallet the step takes from, and what its account
// needs.
func (m *Manager) cover(ctx context.Context, u userData, key domain.CredentialKey, account domain.VenueAccount,
	t domain.Transfer, step domain.SendStep) error {
	credentials, err := m.store.CredentialAccounts(ctx, u.id)
	if err != nil {
		return fmt.Errorf("%w: %w", moves.ErrUnread, err)
	}
	need, err := moves.ReadNeed(ctx, m.store, u.id, credentials, t.Coin)
	if err != nil {
		return fmt.Errorf("%w: %w", moves.ErrUnread, err)
	}
	reader, err := m.venues.Reader(key)
	if err != nil {
		return fmt.Errorf("%w: %w", moves.ErrUnread, err)
	}
	for _, w := range reader.Wallets(ctx) {
		if w.Name == step.FromWallet {
			return moves.Cover(account, w, t.Coin, step.Amount, need(account))
		}
	}
	return fmt.Errorf("the %s wallet: %w", step.FromWallet, moves.ErrUnread)
}

// claim takes step n to be sent now, under the user's lock, with the caps: nil
// when it is not to be sent after all.
func (m *Manager) claim(ctx context.Context, userID, transferID string, n int) (*domain.SendStep, error) {
	limits, err := m.store.ListTransferLimits(ctx, userID)
	if err != nil {
		return nil, err
	}
	settings := m.guard.Settings()
	var claimed *domain.SendStep
	err = m.change(ctx, userID, transferID, func(t *domain.Transfer, all []domain.Transfer) bool {
		claimed = nil
		now := m.now().UTC()
		next := moves.Next(*t)
		if !sendable(*t) || next == nil || next.N != n || t.Send.ApprovedUntil == nil || !now.Before(*t.Send.ApprovedUntil) {
			return false
		}
		if moves.SourceBusy(all, next.FromAccountID) {
			return moves.Wait(t, moves.ReasonInFlight, now)
		}
		// The caps are of the move: they are asked, and its amount counted, when
		// none of it has left.
		if !moves.Moved(*t) {
			var user *domain.TransferLimits
			for _, l := range limits {
				if l.Coin == t.Coin {
					user = &l
				}
			}
			if no := settings.Check(transferguard.Move{
				Coin: t.Coin, Amount: t.Amount, Limits: user,
				Usage: moves.Usage(all, t.Coin, t.To.AccountID, t.ID, now),
			}); no != nil {
				moves.Stop(t, string(no.Rule), now)
				t.Send.Events[len(t.Send.Events)-1].Detail = no.Message
				t.Send.Notes = append(t.Send.Notes, notify.MoveStopped(*t, string(no.Rule)))
				return true
			}
			t.Send.ReservedAt = &now
		}
		next.Attempts++
		if next.ClientID == "" {
			next.ClientID = clientID(t.ID, n, next.Attempts)
		}
		next.State, next.Reason, next.ClaimedAt = domain.SendSubmitting, "", &now
		t.Send.State, t.Send.Reason, t.UpdatedAt = domain.SendSending, "", now
		t.Send.Event(now, n, domain.SendEventClaimed, "")
		c := *next
		claimed = &c
		return true
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// clientID is our id of a call: 32 hex digits, which every venue takes.
func clientID(transferID string, n, attempt int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "gembo move %s %d %d", transferID, n, attempt))
	return hex.EncodeToString(sum[:16])
}

// outcome is what a call that moves money tells: never a failure unless the
// venue said so.
func (m *Manager) outcome(ctx context.Context, mover base.InternalMover, call domain.InternalMove, attempts int,
	receipt domain.MoveReceipt, err error) moves.Outcome {
	switch {
	case err == nil:
		return outcomeOf(receipt)
	case errors.Is(err, base.ErrNotSent):
		return moves.Outcome{State: domain.SendFailed, Reason: moves.ReasonNotSent, Detail: base.ReadProblem(err)}
	case base.IsRefusal(err):
		refused := moves.Outcome{State: domain.SendFailed, Reason: moves.ReasonVenueRefused, Detail: base.ReadProblem(err)}
		if attempts < 2 {
			return refused
		}
		// A call with this id was made before, and may be what the venue refuses.
		found, findErr := mover.FindMove(ctx, call)
		switch {
		case findErr == nil:
			return outcomeOf(found)
		case errors.Is(findErr, base.ErrMoveNotFound):
			return refused
		}
		return moves.Outcome{State: domain.SendUnknown, Reason: moves.ReasonUnknown, Detail: base.ReadProblem(findErr)}
	}
	return moves.Outcome{State: domain.SendUnknown, Reason: moves.ReasonUnknown, Detail: base.ReadProblem(err)}
}

func outcomeOf(r domain.MoveReceipt) moves.Outcome {
	o := moves.Outcome{State: domain.SendSubmitted, VenueID: r.VenueID}
	switch r.Status {
	case domain.MoveDone:
		o.State = domain.SendCredited
	case domain.MoveFailed:
		o.State, o.Reason = domain.SendFailed, moves.ReasonVenueFailed
	}
	return o
}

func (m *Manager) record(ctx context.Context, userID, transferID string, n int, o moves.Outcome) error {
	return m.change(ctx, userID, transferID, func(t *domain.Transfer, _ []domain.Transfer) bool {
		s := moves.Step(t, n)
		if s == nil {
			return false
		}
		before, events := *s, len(t.Send.Events)
		moves.Apply(t, n, o, m.now().UTC())
		return s.State != before.State || s.VenueID != before.VenueID || len(t.Send.Events) != events
	})
}

// due says whether it is time to ask what became of a step.
func (m *Manager) due(s domain.SendStep) bool {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	at, known := m.lookupAt[s.ID]
	if !known {
		// A step this run did not send: its claimer may still be at it.
		return s.State != domain.SendSubmitting || s.ClaimedAt == nil || now.Sub(*s.ClaimedAt) >= claimGrace
	}
	return !now.Before(at)
}

// schedule says that a step was just asked about.
func (m *Manager) schedule(stepID string) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lookupAt[stepID] = now.Add(lookupSoon)
}

// next says when to ask again about a step that is being asked about.
func (m *Manager) next(s domain.SendStep) {
	now := m.now()
	wait := lookupSoon
	if s.ClaimedAt != nil {
		switch age := now.Sub(*s.ClaimedAt); {
		case age > giveUp:
			wait = 100 * 365 * 24 * time.Hour
		case age > soonFor:
			wait = lookupLater
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lookupAt[s.ID] = now.Add(wait)
}

// lookUp asks the venue what became of a step, and records what it tells.
func (m *Manager) lookUp(ctx context.Context, u userData, all []domain.Transfer, t domain.Transfer, s domain.SendStep) error {
	m.next(s)
	// untold is the outcome of a step that was claimed and of which nothing can
	// be told: it may have left.
	untold := func(reason, detail string) error {
		if s.State != domain.SendSubmitting {
			return nil
		}
		return m.record(ctx, u.id, t.ID, s.N, moves.Outcome{State: domain.SendUnknown, Reason: reason, Detail: detail})
	}
	ends, ok := m.ends(u, s)
	if !ok {
		return untold(moves.ReasonAccountGone, "an account of the step is not there any more")
	}
	key, err := m.venueKey(u, s.KeyAccountID)
	if err != nil {
		return untold(moves.ReasonNoKey, "")
	}
	mover, err := m.venues.Mover(key, nil) // a lookup sends nothing
	if err != nil {
		return untold(moves.ReasonNoKey, base.ReadProblem(err))
	}
	call := moves.Call(s, t.Coin, ends)
	for _, other := range all {
		if other.Send == nil {
			continue
		}
		for _, o := range other.Send.Steps {
			if o.ID != s.ID && o.VenueID != "" {
				call.Known = append(call.Known, o.VenueID)
			}
		}
	}
	receipt, err := mover.FindMove(m.paced(ctx, u.keys[s.KeyAccountID].ID), call)
	switch {
	case err == nil:
		return m.record(ctx, u.id, t.ID, s.N, outcomeOf(receipt))
	case errors.Is(err, base.ErrMoveNotFound):
		if s.State == domain.SendSubmitted && s.SentAt != nil && m.now().Sub(*s.SentAt) >= listGrace {
			return m.record(ctx, u.id, t.ID, s.N, moves.Outcome{State: domain.SendUnknown, Reason: moves.ReasonNotListed})
		}
		return untold(moves.ReasonNotListed, "")
	}
	m.log.Warn("look up a step", "user", u.id, "transfer", t.ID, "step", s.N, "error", strings.TrimSpace(base.ReadProblem(err)))
	return untold(moves.ReasonUnknown, base.ReadProblem(err))
}
