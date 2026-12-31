package walletmanager_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/moveplan"
	"github.com/zeroclap/gembo/internal/pkg/moves"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
	"github.com/zeroclap/gembo/internal/pkg/transferkey"
	walletmanager "github.com/zeroclap/gembo/internal/service/wallet-manager"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// The venue: balances by account and wallet, and the moves made. A call named in
// next takes its fate.
type venue struct {
	mu       sync.Mutex
	balances map[string]decimal.Decimal // account/wallet
	made     map[string]domain.InternalMove
	calls    []string // client ids, one for every Move that reached the venue
	next     []fate
	names    map[string]string // sub-account name by uid
	lookups  int
}

type fate int

const (
	ok         fate = iota
	pending         // taken, not finished yet
	refused         // the venue says no
	lostBefore      // the call is lost before the venue takes it
	lostAfter       // the venue takes it, and the reply is lost
	crash           // the process stops before the call returns, after the venue took it
)

func newVenue() *venue {
	return &venue{balances: map[string]decimal.Decimal{}, made: map[string]domain.InternalMove{}, names: map[string]string{}}
}

var errLost = errors.New(`bybit {"retCode":10016,"retMsg":"connection reset"}`)

type mover struct {
	v       *venue
	account string
}

func (m mover) SubAccount(_ context.Context, uid, _ string) (string, error) {
	m.v.mu.Lock()
	defer m.v.mu.Unlock()
	return m.v.names[uid], nil
}

type crashed struct{}

func (m mover) Move(ctx context.Context, mv domain.InternalMove) (domain.MoveReceipt, error) {
	m.v.mu.Lock()
	defer m.v.mu.Unlock()
	f := ok
	if len(m.v.next) > 0 {
		f, m.v.next = m.v.next[0], m.v.next[1:]
	}
	m.v.calls = append(m.v.calls, mv.ClientID)
	if _, dup := m.v.made[mv.ClientID]; dup {
		return domain.MoveReceipt{}, errors.New("an id that is in use")
	}
	switch f {
	case refused:
		return domain.MoveReceipt{}, fmt.Errorf("%w: not enough", base.ErrRefused)
	case lostBefore:
		return domain.MoveReceipt{}, errLost
	}
	m.v.made[mv.ClientID] = mv
	m.v.apply(mv)
	switch f {
	case lostAfter:
		return domain.MoveReceipt{}, errLost
	case crash:
		panic(crashed{})
	case pending:
		return domain.MoveReceipt{VenueID: "v-" + mv.ClientID[:6], Status: domain.MovePending}, nil
	}
	return domain.MoveReceipt{VenueID: "v-" + mv.ClientID[:6], Status: domain.MoveDone}, nil
}

func (m mover) FindMove(_ context.Context, mv domain.InternalMove) (domain.MoveReceipt, error) {
	m.v.mu.Lock()
	defer m.v.mu.Unlock()
	m.v.lookups++
	if _, ok := m.v.made[mv.ClientID]; !ok {
		return domain.MoveReceipt{}, base.ErrMoveNotFound
	}
	return domain.MoveReceipt{VenueID: "v-" + mv.ClientID[:6], Status: domain.MoveDone}, nil
}

// apply moves the balances; the account is by uid, and the wallets named.
func (v *venue) apply(m domain.InternalMove) {
	from, to := m.FromUID+"/"+m.FromWallet, m.ToUID+"/"+m.ToWallet
	v.balances[from] = v.balances[from].Sub(m.Amount)
	v.balances[to] = v.balances[to].Add(m.Amount)
}

func (v *venue) balance(account, wallet string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.balances[account+"/"+wallet].String()
}

type reader struct {
	base.AccountReader
	v       *venue
	account string // uid
}

func (r reader) Wallets(context.Context) []domain.Wallet {
	r.v.mu.Lock()
	defer r.v.mu.Unlock()
	now := time.Now().UTC()
	var out []domain.Wallet
	for _, name := range []string{domain.WalletFunding, domain.WalletTrading} {
		amount := r.v.balances[r.account+"/"+name]
		out = append(out, domain.Wallet{Name: name, ReadAt: &now, Amounts: []domain.WalletAmount{
			{Coin: "USDT", Total: amount, Free: decimal.NewNullDecimal(amount)},
		}})
	}
	return out
}

// venues gives movers and readers for keys whose API key is the account's uid.
type venues struct{ v *venue }

func (s venues) Mover(key domain.CredentialKey, g *transferguard.Guard) (base.InternalMover, error) {
	return transferguard.Wrap(mover{s.v, key.APIKey}, g), nil
}

func (s venues) Reader(key domain.CredentialKey) (base.AccountReader, error) {
	return reader{v: s.v, account: key.APIKey}, nil
}

// opener opens a key that is its account's uid.
type opener struct{}

func (opener) Open(b transferkey.Binding, sealed []byte) (transferkey.Secrets, error) {
	return transferkey.Secrets{APIKey: string(sealed), APISecret: "s"}, nil
}

const (
	user      = "u1"
	masterUID = "100"
	subUID    = "200"
)

type world struct {
	t       *testing.T
	store   *storetest.Moves
	venue   *venue
	manager *walletmanager.Manager
	mode    transferguard.Mode
	clock   time.Time
	mu      sync.Mutex
	master  domain.VenueAccount
	sub     domain.VenueAccount
}

func settings(mode transferguard.Mode) transferguard.Settings {
	caps := config.TransferCaps{PerTransfer: dec("1000"), PerDay: dec("2000"), PerDestinationPerDay: dec("2000"), InTransit: dec("1000")}
	return transferguard.Settings{Env: config.EnvCI, Mode: mode, InternalMoves: true, Ceilings: map[string]config.TransferCaps{"USDT": caps}}
}

func (w *world) now() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.clock
}

func (w *world) advanceClock(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clock = w.clock.Add(d)
}

func (w *world) newManager() *walletmanager.Manager {
	return walletmanager.New(w.store, opener{}, venues{w.venue}, transferguard.New(settings(w.mode)),
		slog.New(slog.DiscardHandler), walletmanager.WithClock(w.now))
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	w := &world{t: t, store: storetest.NewMoves(), venue: newVenue(), mode: transferguard.ModeLive,
		clock: time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)}
	w.store.Users[user] = domain.User{ID: user, CanMoveFunds: true}
	save := func(a domain.VenueAccount) domain.VenueAccount {
		saved, err := w.store.SaveVenueAccount(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		return *saved
	}
	w.master = save(domain.VenueAccount{UserID: user, ExchangeID: "bybit", VenueUID: masterUID, Kind: domain.VenueAccountMaster, Label: "master"})
	w.sub = save(domain.VenueAccount{UserID: user, ExchangeID: "bybit", VenueUID: subUID, Kind: domain.VenueAccountSub,
		ParentUID: masterUID, Label: "sub"})
	for i, a := range []domain.VenueAccount{w.master, w.sub} {
		if err := w.store.CreateTransferKey(ctx, &domain.TransferKey{
			ID: fmt.Sprintf("key-%d", i), UserID: user, AccountID: a.ID, ExchangeID: "bybit", VenueUID: a.VenueUID,
			Sealed: []byte(a.VenueUID),
		}); err != nil {
			t.Fatal(err)
		}
	}
	w.limits("1000", "2000")
	w.venue.balances[masterUID+"/trading"] = dec("500")
	w.venue.balances[masterUID+"/funding"] = dec("500")
	w.manager = w.newManager()
	return w
}

func (w *world) limits(perTransfer, perDay string) {
	w.t.Helper()
	if err := w.store.SetTransferLimits(context.Background(), user, domain.TransferLimits{
		Coin: "USDT", PerTransfer: dec(perTransfer), PerDay: dec(perDay), PerDestinationPerDay: dec(perDay), InTransit: dec("1000"),
	}); err != nil {
		w.t.Fatal(err)
	}
}

// move stores an approved move from the master's trading wallet to the sub's,
// which is two steps.
func (w *world) move(amount string) domain.Transfer {
	w.t.Helper()
	snapshot := domain.AccountSnapshot{AccountID: w.master.ID, Wallets: reader{v: w.venue, account: masterUID}.Wallets(context.Background())}
	plan := moveplan.Make(moveplan.Input{
		Coin: "USDT", Amount: dec(amount), FromID: w.master.ID, FromWallet: domain.WalletTrading, ToID: w.sub.ID, Send: true,
		Accounts: []moveplan.Account{
			{VenueAccount: w.master, Name: "master", Snapshot: snapshot},
			{VenueAccount: w.sub, Name: "sub", Snapshot: domain.AccountSnapshot{Wallets: reader{v: w.venue, account: subUID}.Wallets(context.Background())}},
		},
		Now: time.Now(),
	})
	if !plan.Possible {
		w.t.Fatalf("plan: %v", plan.Blockers)
	}
	steps, err := moves.SendSteps(plan.Steps, map[string]domain.VenueAccount{w.master.ID: w.master, w.sub.ID: w.sub},
		func(string) bool { return true })
	if err != nil {
		w.t.Fatal(err)
	}
	now := w.now()
	stored, err := w.store.ChangeTransfers(context.Background(), user, func([]domain.Transfer) ([]domain.Transfer, error) {
		t := domain.Transfer{
			Coin: "USDT", Amount: dec(amount), From: domain.TransferEnd{AccountID: w.master.ID, ExchangeID: "bybit", Wallet: "trading"},
			To: domain.TransferEnd{AccountID: w.sub.ID, ExchangeID: "bybit", Wallet: plan.To.Wallet}, Status: domain.TransferWaiting,
			Steps: plan.Steps, CreatedAt: now, Send: &domain.Send{Steps: steps},
		}
		moves.Approve(&t, now)
		return []domain.Transfer{t}, nil
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return stored[0]
}

func (w *world) get(id string) domain.Transfer {
	w.t.Helper()
	got, err := w.store.GetTransfer(context.Background(), user, id)
	if err != nil || got == nil {
		w.t.Fatal(got, err)
	}
	return *got
}

// pass runs one pass, surviving a crash of the process in the middle of it: the
// manager is then another one.
func (w *world) pass() {
	w.t.Helper()
	defer func() {
		if r := recover(); r != nil {
			if _, ours := r.(crashed); !ours {
				panic(r)
			}
			w.manager = w.newManager()
		}
	}()
	if err := w.manager.Advance(context.Background(), user); err != nil {
		w.t.Logf("advance: %v", err)
	}
}

// settle runs passes over time until nothing changes.
func (w *world) settle() {
	for range 10 {
		w.pass()
		w.advanceClock(2 * time.Minute)
	}
}

// states are the states of the steps of a move.
func states(t domain.Transfer) []domain.SendStepState {
	var out []domain.SendStepState
	for _, s := range t.Send.Steps {
		out = append(out, s.State)
	}
	return out
}

func sent(t *testing.T, w *world, want int) {
	t.Helper()
	if len(w.venue.calls) != want {
		t.Errorf("the venue was called %d times, want %d", len(w.venue.calls), want)
	}
	seen := map[string]bool{}
	for _, id := range w.venue.calls {
		if seen[id] {
			t.Errorf("the call %s was made twice", id)
		}
		seen[id] = true
	}
}

func TestAMoveIsSentStepByStep(t *testing.T) {
	w := newWorld(t)
	move := w.move("100")
	if len(move.Send.Steps) != 2 {
		t.Fatalf("steps = %+v", move.Send.Steps)
	}
	w.pass()
	got := w.get(move.ID)
	if got.Status != domain.TransferCredited || got.Send.State != domain.SendDone {
		t.Fatalf("status = %s, send %s %s, steps %v", got.Status, got.Send.State, got.Send.Reason, states(got))
	}
	sent(t, w, 2)
	for account, want := range map[string]string{masterUID + "/trading": "400", masterUID + "/funding": "500", subUID + "/trading": "100"} {
		parts := account
		if b := w.venue.balances[parts].String(); b != want {
			t.Errorf("%s holds %s, want %s", account, b, want)
		}
	}
	if len(w.store.Notifications()) != 1 || w.store.Notifications()[0].Topic != domain.TopicTransferDone {
		t.Errorf("notifications = %+v", w.store.Notifications())
	}
}

func TestALostReplyIsLookedUpAndNeverSentAgain(t *testing.T) {
	w := newWorld(t)
	move := w.move("100")
	w.venue.next = []fate{lostAfter}
	w.pass()
	got := w.get(move.ID)
	if got.Send.Steps[0].State != domain.SendUnknown || got.Status != domain.TransferSent {
		t.Fatalf("status = %s, steps %v", got.Status, states(got))
	}
	sent(t, w, 1)
	w.settle()
	got = w.get(move.ID)
	if got.Status != domain.TransferCredited {
		t.Fatalf("status = %s, send %+v", got.Status, got.Send)
	}
	sent(t, w, 2)
	if b := w.venue.balance(subUID, "trading"); b != "100" {
		t.Errorf("the sub holds %s", b)
	}
}

func TestACallThatTheVenueNeverTookStaysUnknownUntilTheOperatorSays(t *testing.T) {
	w := newWorld(t)
	move := w.move("100")
	w.venue.next = []fate{lostBefore}
	w.settle()
	got := w.get(move.ID)
	if got.Send.Steps[0].State != domain.SendUnknown {
		t.Fatalf("steps %v", states(got))
	}
	sent(t, w, 1)
	topics := []domain.NotificationTopic{}
	for _, n := range w.store.Notifications() {
		topics = append(topics, n.Topic)
	}
	if !slices.Equal(topics, []domain.NotificationTopic{domain.TopicTransferUnknown}) {
		t.Errorf("notifications = %v", topics)
	}

	// The operator says it was not made: it is planned again, with the same id,
	// and nothing is sent until it is confirmed.
	first := got.Send.Steps[0].ClientID
	change := func(f func(*domain.Transfer) error) {
		t.Helper()
		if _, err := w.store.ChangeTransfers(context.Background(), user, func(all []domain.Transfer) ([]domain.Transfer, error) {
			return all[:1], f(&all[0])
		}); err != nil {
			t.Fatal(err)
		}
	}
	change(func(tr *domain.Transfer) error { return moves.Resolve(tr, 1, false, w.now()) })
	w.settle()
	sent(t, w, 1)
	if got = w.get(move.ID); got.Send.State != domain.SendStopped || got.Send.Steps[0].ClientID != first {
		t.Fatalf("send = %+v", got.Send)
	}
	change(func(tr *domain.Transfer) error {
		if err := moves.Resumable(*tr); err != nil {
			return err
		}
		moves.Resume(tr)
		moves.Approve(tr, w.now())
		return nil
	})
	w.settle()
	if got = w.get(move.ID); got.Status != domain.TransferCredited {
		t.Fatalf("status = %s, send %+v", got.Status, got.Send)
	}
	if w.venue.calls[0] != first || w.venue.calls[1] != first {
		t.Errorf("calls = %v, want the step's id again", w.venue.calls)
	}
}

// Whatever the venue does at each call of a two-step move, nothing is made twice
// and money is never lost.
func TestEveryFateAtEveryStepNeverMovesTwice(t *testing.T) {
	fates := []fate{ok, pending, refused, lostBefore, lostAfter, crash}
	names := []string{"ok", "pending", "refused", "lost before", "lost after", "crash"}
	for i, first := range fates {
		for j, second := range fates {
			t.Run(names[i]+", then "+names[j], func(t *testing.T) {
				w := newWorld(t)
				move := w.move("100")
				w.venue.next = []fate{first, second}
				w.settle()
				got := w.get(move.ID)

				// The total is what it was: a move is made once or not at all.
				total := decimal.Zero
				for _, b := range w.venue.balances {
					total = total.Add(b)
				}
				if total.String() != "1000" {
					t.Errorf("the venue holds %s", total)
				}
				for _, b := range []struct{ account, wallet string }{{masterUID, "trading"}, {subUID, "trading"}} {
					if v := w.venue.balance(b.account, b.wallet); v != "500" && v != "400" && v != "0" && v != "100" {
						t.Errorf("%s/%s holds %s: a move was made twice", b.account, b.wallet, v)
					}
				}
				sent(t, w, len(w.venue.calls))
				// What Gembo calls credited has arrived, and what it calls failed
				// was never made.
				for _, s := range got.Send.Steps {
					_, made := w.venue.made[s.ClientID]
					switch s.State {
					case domain.SendCredited:
						if !made {
							t.Errorf("step %d is credited and was not made", s.N)
						}
					case domain.SendFailed, domain.SendPlanned:
						if made {
							t.Errorf("step %d is %s and was made", s.N, s.State)
						}
					case domain.SendSubmitting:
						t.Errorf("step %d is left claimed", s.N)
					}
				}
				if got.Status == domain.TransferCredited && w.venue.balance(subUID, "trading") != "100" {
					t.Error("credited, and the sub does not have it")
				}
			})
		}
	}
}

func TestAMoveStoppedHalfWaySaysWhereItsMoneyIsAndGoesOn(t *testing.T) {
	w := newWorld(t)
	move := w.move("100")
	w.venue.next = []fate{ok, refused}
	w.settle()
	got := w.get(move.ID)
	if got.Send.State != domain.SendStopped || got.Send.Reason != moves.ReasonVenueRefused {
		t.Fatalf("send = %+v", got.Send)
	}
	at, sure := got.Send.MoneyAt()
	if !sure || at.AccountID != w.master.ID || at.Wallet != "funding" {
		t.Errorf("money is at %+v, %v", at, sure)
	}
	sent(t, w, 2)

	if _, err := w.store.ChangeTransfers(context.Background(), user, func(all []domain.Transfer) ([]domain.Transfer, error) {
		moves.Resume(&all[0])
		moves.Approve(&all[0], w.now())
		return all[:1], nil
	}); err != nil {
		t.Fatal(err)
	}
	w.settle()
	if got = w.get(move.ID); got.Status != domain.TransferCredited {
		t.Fatalf("send = %+v", got.Send)
	}
	sent(t, w, 3)
	if b := w.venue.balance(subUID, "trading"); b != "100" {
		t.Errorf("the sub holds %s", b)
	}
}

func TestWhatKeepsAMoveFromBeingSent(t *testing.T) {
	ctx := context.Background()
	position := func(w *world, status domain.PositionStatus, collateral string) {
		w.store.Credentials[user] = map[string]string{"cred": w.master.ID}
		w.store.Positions = append(w.store.Positions, domain.Position{
			ID: "p", UserID: user, Status: status, Symbol: "BTC/USDT:USDT", LongExchangeID: "bybit", LongCredentialID: "cred",
			LongFilledQty: dec("1"), LongCollateral: dec(collateral), ShortExchangeID: "okx", ShortCredentialID: "other",
		})
	}
	for _, tc := range []struct {
		name   string
		setup  func(w *world)
		state  domain.SendState
		reason string
		sends  int
	}{
		{"the right to move was taken away", func(w *world) { w.store.Users[user] = domain.User{ID: user} },
			domain.SendStopped, moves.ReasonNotAllowed, 0},
		{"the user is gone", func(w *world) { delete(w.store.Users, user) }, domain.SendStopped, moves.ReasonNotAllowed, 0},
		{"kill switch holds", func(w *world) { w.store.Kill.Halted = true }, domain.SendApproved, "kill_switch", 0},
		{"a pause holds", func(w *world) { _ = w.store.PauseTransfers(ctx, user) }, domain.SendApproved, "paused", 0},
		{"a busy account holds", func(w *world) { w.store.Busy[user] = map[string]string{w.master.ID: "x"} },
			domain.SendApproved, moves.ReasonBusy, 0},
		{"an approval that ran out", func(w *world) { w.advanceClock(moves.ApprovalLife) }, domain.SendStopped, moves.ReasonApprovalExpired, 0},
		{"a dry run", func(w *world) { w.mode = transferguard.ModeDryRun; w.manager = w.newManager() }, domain.SendStopped, "dry_run", 0},
		{"the guard off", func(w *world) { w.mode = transferguard.ModeOff; w.manager = w.newManager() }, domain.SendStopped, "guard_off", 0},
		{"no limits", func(w *world) { _, _ = w.store.DeleteTransferLimits(ctx, user, "USDT") }, domain.SendStopped, "no_user_limit", 0},
		{"over the limit of one move", func(w *world) { w.limits("50", "2000") }, domain.SendStopped, "per_transfer", 0},
		{"another user has the account too", func(w *world) {
			if _, err := w.store.SaveVenueAccount(ctx, domain.VenueAccount{UserID: "u2", ExchangeID: "bybit", VenueUID: masterUID}); err != nil {
				panic(err)
			}
		}, domain.SendStopped, moves.ReasonShared, 0},
		{"no key", func(w *world) { _, _ = w.store.DeleteTransferKey(ctx, user, "key-0") }, domain.SendStopped, moves.ReasonNoKey, 0},
		{"the trading wallet keeps what positions need", func(w *world) { position(w, domain.PositionStatusOpen, "450") },
			domain.SendStopped, moves.ReasonNotCovered, 0},
		{"a margin that is not read", func(w *world) { position(w, domain.PositionStatusOpen, "0") }, domain.SendStopped, moves.ReasonNotCovered, 0},
		{"enough beyond what positions need", func(w *world) { position(w, domain.PositionStatusOpen, "300") }, domain.SendDone, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			move := w.move("100")
			tc.setup(w)
			w.pass()
			got := w.get(move.ID)
			if got.Send.State != tc.state || got.Send.Reason != tc.reason {
				t.Errorf("send = %s %q, want %s %q (%+v)", got.Send.State, got.Send.Reason, tc.state, tc.reason, got.Send.Events)
			}
			sent(t, w, tc.sends)
		})
	}
}

func TestAHeldMoveGoesOnWhenWhatHeldItIsOver(t *testing.T) {
	w := newWorld(t)
	move := w.move("100")
	w.store.Kill.Halted = true
	w.pass()
	sent(t, w, 0)
	w.store.Kill.Halted = false
	w.pass()
	if got := w.get(move.ID); got.Status != domain.TransferCredited {
		t.Fatalf("send = %+v", got.Send)
	}
}

func TestTheCapsOfADayHoldAcrossMoves(t *testing.T) {
	w := newWorld(t)
	w.limits("100", "150")
	first, second := w.move("100"), w.move("100")
	w.settle()
	if got := w.get(first.ID); got.Status != domain.TransferCredited {
		t.Errorf("first = %+v", got.Send)
	}
	got := w.get(second.ID)
	if got.Send.State != domain.SendStopped || got.Send.Reason != "per_day" {
		t.Errorf("second = %s %s", got.Send.State, got.Send.Reason)
	}
	sent(t, w, 2)
}

// A move that did not leave counts against no cap.
func TestARefusedMoveDoesNotSpendTheCap(t *testing.T) {
	w := newWorld(t)
	w.limits("100", "150")
	first := w.move("100")
	w.venue.next = []fate{refused}
	w.settle()
	if got := w.get(first.ID); got.Send.State != domain.SendStopped {
		t.Fatalf("first = %+v", got.Send)
	}
	second := w.move("100")
	w.settle()
	if got := w.get(second.ID); got.Status != domain.TransferCredited {
		t.Errorf("second = %+v", got.Send)
	}
}

// Two managers on one user never send a step twice.
func TestTwoManagersSendEachStepOnce(t *testing.T) {
	w := newWorld(t)
	move := w.move("100")
	other := w.newManager()
	var wg sync.WaitGroup
	for _, m := range []*walletmanager.Manager{w.manager, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				if err := m.Advance(context.Background(), user); err != nil {
					t.Log(err)
				}
			}
		}()
	}
	wg.Wait()
	if got := w.get(move.ID); got.Status != domain.TransferCredited {
		t.Fatalf("send = %+v", got.Send)
	}
	sent(t, w, 2)
}
