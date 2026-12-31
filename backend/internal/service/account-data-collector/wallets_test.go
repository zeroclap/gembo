package accountdatacollector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// reader is one key's view of an account.
type reader struct {
	mu        sync.Mutex
	info      domain.KeyInfo
	err       error
	wallets   []domain.Wallet
	networks  []domain.CoinNetwork
	movements map[domain.MovementKind][]domain.Movement
	fails     map[domain.MovementKind]error
	asked     []base.MovementQuery
	addressed []base.AddressQuery
	reads     int
	block     chan struct{}
}

func (r *reader) InspectKey(context.Context) (domain.KeyInfo, error) { return r.info, r.err }

func (r *reader) Wallets(context.Context) []domain.Wallet {
	if r.block != nil {
		<-r.block
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	return append([]domain.Wallet{}, r.wallets...)
}

func (r *reader) Networks(context.Context, []string) ([]domain.CoinNetwork, error) {
	return r.networks, nil
}

func (r *reader) Movements(_ context.Context, q base.MovementQuery) ([]domain.Movement, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, q)
	return append([]domain.Movement{}, r.movements[q.Kind]...), r.fails[q.Kind]
}

func (r *reader) Addresses(_ context.Context, q base.AddressQuery) ([]domain.DepositAddress, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addressed = append(r.addressed, q)
	// An address of each coin asked for, and none of USDC.
	var out []domain.DepositAddress
	for coin := range q.Chains {
		if coin != "USDC" {
			out = append(out, domain.DepositAddress{Coin: coin, Chain: "TRX", Address: "T" + q.SubUID})
		}
	}
	return out, nil
}

// follower is the wallet reading of one venue over readers, by API key.
type follower struct {
	*venueWallets
	stored *storetest.VenueAccounts
	creds  []domain.ExchangeCredential
	logs   *logBuffer
}

func newFollower(t *testing.T, readers map[string]*reader, creds ...domain.ExchangeCredential) *follower {
	t.Helper()
	f := &follower{stored: storetest.NewVenueAccounts(), creds: creds, logs: &logBuffer{}}
	f.stored.OnCheck = func(id, account string, check domain.KeyCheck) {
		for i := range f.creds {
			if f.creds[i].ID == id {
				f.creds[i].Check = &check
				if account != "" {
					f.creds[i].VenueAccountID = account
				}
			}
		}
	}
	w := &wallets{
		credentials: func(context.Context) ([]domain.ExchangeCredential, error) {
			return append([]domain.ExchangeCredential{}, f.creds...), nil
		},
		accounts: f.stored, snapshots: f.stored, logger: slog.New(slog.NewTextHandler(f.logs, nil)), timing: defaultWalletTiming,
		budgets: map[string]time.Duration{"bybit": time.Microsecond},
		newReader: func(_ *slog.Logger, key domain.CredentialKey) (base.AccountReader, error) {
			r, ok := readers[key.APIKey]
			if !ok {
				return nil, base.Unavailable{Reason: "not covered"}
			}
			return r, nil
		},
	}
	f.venueWallets = w.venue("bybit")
	return f
}

// settle does everything that is due at now.
func (f *follower) settle(t *testing.T, now time.Time) {
	t.Helper()
	for range 200 {
		inv, err := f.load(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !f.step(context.Background(), inv, now) {
			return
		}
	}
	t.Fatal("there is always something due")
}

func (f *follower) snapshotOf(t *testing.T, id string) domain.AccountSnapshot {
	t.Helper()
	all, _ := f.stored.GetAccountSnapshots(context.Background(), []string{id})
	snap, ok := all[id]
	if !ok {
		t.Fatalf("no snapshot of %s", id)
	}
	return snap
}

func yes() *bool { b := true; return &b }

func sub() domain.KeyInfo {
	return domain.KeyInfo{AccountUID: "987654321", Kind: domain.VenueAccountSub, ParentUID: "100", Read: yes()}
}

func holds(name, amount string) domain.Wallet {
	return base.ReadWallet(name, []domain.WalletAmount{{Coin: "USDT", Total: decimal.RequireFromString(amount)}}, nil)
}

func TestWalletsOfAnAccountWithTwoKeysAreReadOnce(t *testing.T) {
	r := &reader{info: sub(), wallets: []domain.Wallet{holds("funding", "5"), holds("trading", "7")}}
	f := newFollower(t, map[string]*reader{"a": r, "b": r},
		domain.ExchangeCredential{ID: "1", UserID: "u", ExchangeID: "bybit", APIKey: "a"},
		domain.ExchangeCredential{ID: "2", UserID: "u", ExchangeID: "bybit", APIKey: "b"},
		domain.ExchangeCredential{ID: "3", UserID: "u", ExchangeID: "okx", APIKey: "a"})
	f.settle(t, time.Now())

	accounts, _ := f.stored.ListVenueAccounts(context.Background(), "u")
	if len(accounts) != 1 || f.stored.Links["1"] != accounts[0].ID || f.stored.Links["2"] != accounts[0].ID {
		t.Fatalf("accounts %+v, links %v; want one account of both keys", accounts, f.stored.Links)
	}
	if _, ok := f.stored.Checks["3"]; ok {
		t.Error("another venue's key was checked here")
	}
	if r.reads != 1 {
		t.Errorf("the account was read %d times, want once", r.reads)
	}
	snap := f.snapshotOf(t, accounts[0].ID)
	if len(snap.Wallets) != 2 || !snap.Wallets[1].Known(time.Now()) || len(snap.Addresses) != 1 {
		t.Errorf("snapshot = %+v", snap)
	}
	if strings.Contains(f.logs.String(), "987654321") {
		t.Errorf("the venue's id of the account is in the log:\n%s", f.logs)
	}
}

// A read key is used before the trading key, and a sub-account's addresses are
// asked for with its master account's.
func TestWhichKeyReads(t *testing.T) {
	trading := &reader{info: sub()}
	own := &reader{}
	master := &reader{wallets: []domain.Wallet{holds("funding", "1")}}
	f := newFollower(t, map[string]*reader{"trading": trading, "read": own, "master": master},
		domain.ExchangeCredential{ID: "1", UserID: "u", ExchangeID: "bybit", APIKey: "trading"})
	ctx := context.Background()
	child, _ := f.stored.SaveVenueAccount(ctx, domain.VenueAccount{UserID: "u", ExchangeID: "bybit", VenueUID: "987654321", Kind: domain.VenueAccountSub, ParentUID: "100"})
	parent, _ := f.stored.SaveVenueAccount(ctx, domain.VenueAccount{UserID: "u", ExchangeID: "bybit", VenueUID: "100", Kind: domain.VenueAccountMaster})
	// Another user's account of the same number is nobody's master here.
	stranger, _ := f.stored.SaveVenueAccount(ctx, domain.VenueAccount{UserID: "v", ExchangeID: "bybit", VenueUID: "100", Kind: domain.VenueAccountMaster})
	ok := &domain.KeyCheck{Status: domain.KeyCheckOK, CheckedAt: time.Now()}
	for _, k := range []domain.VenueAccountKey{
		{UserID: "u", AccountID: child.ID, APIKey: "read", Check: ok}, {UserID: "u", AccountID: parent.ID, APIKey: "master", Check: ok},
		{UserID: "v", AccountID: stranger.ID, APIKey: "none", Check: ok},
	} {
		if err := f.stored.CreateVenueAccountKey(ctx, &k); err != nil {
			t.Fatal(err)
		}
	}
	f.settle(t, time.Now())
	if trading.reads != 0 || own.reads != 1 || master.reads != 1 {
		t.Errorf("reads: trading key %d, read key %d, master's %d; want 0, 1, 1", trading.reads, own.reads, master.reads)
	}
	if snap := f.snapshotOf(t, child.ID); len(snap.Addresses) != 1 || snap.Addresses[0].Address != "T987654321" {
		t.Errorf("the sub-account's addresses = %+v, want them from the master account's key", snap.Addresses)
	}
	for _, q := range own.asked {
		if q.AccountUID != "987654321" {
			t.Errorf("movements were asked for %q", q.AccountUID)
		}
	}
}

func TestAWalletThatFailsKeepsWhatWasLastRead(t *testing.T) {
	r := &reader{info: sub(), wallets: []domain.Wallet{holds("funding", "5"), holds("trading", "7")}}
	f := newFollower(t, map[string]*reader{"a": r}, domain.ExchangeCredential{ID: "1", UserID: "u", ExchangeID: "bybit", APIKey: "a"})
	now := time.Now()
	f.settle(t, now)
	id := f.stored.Links["1"]
	first := f.snapshotOf(t, id).Wallets[0].ReadAt

	failed := base.ReadWallet("funding", nil, &ccxt.Error{Type: "PermissionDenied", Message: "uid 987654321"})
	r.wallets = []domain.Wallet{failed, holds("trading", "8")}
	f.settle(t, now.Add(61*time.Second))
	w := f.snapshotOf(t, id).Wallets
	if w[0].Problem == "" || len(w[0].Amounts) != 1 || !w[0].ReadAt.Equal(*first) {
		t.Errorf("funding = %+v, want the first reading and its time", w[0])
	}
	if w[1].Problem != "" || w[1].Amounts[0].Total.String() != "8" {
		t.Errorf("trading = %+v, want the new reading", w[1])
	}
	if w[0].Known(now.Add(domain.WalletFreshFor + time.Minute)) {
		t.Error("an old reading still counts as known")
	}
	if n := strings.Count(f.logs.String(), "wallets: funding wallet"); n != 1 || strings.Contains(f.logs.String(), "987654321") {
		t.Errorf("logged %d times:\n%s", n, f.logs)
	}

	// A wallet never read has no amounts, and is not one that holds nothing.
	r2 := &reader{info: sub(), wallets: []domain.Wallet{failed}}
	f = newFollower(t, map[string]*reader{"a": r2}, domain.ExchangeCredential{ID: "1", UserID: "u", ExchangeID: "bybit", APIKey: "a"})
	f.settle(t, now)
	if w := f.snapshotOf(t, f.stored.Links["1"]).Wallets[0]; w.ReadAt != nil || w.Problem == "" {
		t.Errorf("a wallet never read = %+v", w)
	}
}

func TestMovementsAreReadFromWhereTheyEnded(t *testing.T) {
	now := time.Now().UTC()
	pending := domain.Movement{Kind: domain.MovementWithdrawal, VenueID: "w1", Coin: "USDT", Amount: decimal.NewFromInt(5), Status: domain.MovementPending, At: now.Add(-3 * time.Hour)}
	r := &reader{info: sub(), movements: map[domain.MovementKind][]domain.Movement{domain.MovementWithdrawal: {pending}},
		fails: map[domain.MovementKind]error{domain.MovementAccount: &ccxt.Error{Type: "PermissionDenied"}}}
	f := newFollower(t, map[string]*reader{"a": r}, domain.ExchangeCredential{ID: "1", UserID: "u", ExchangeID: "bybit", APIKey: "a"})
	f.settle(t, now)
	id := f.stored.Links["1"]
	spanOf := func(kind domain.MovementKind) *domain.MovementSpan {
		spans, _ := f.stored.ListMovementSpans(context.Background(), "u")
		for _, s := range spans {
			if s.Kind == kind {
				return &s
			}
		}
		return nil
	}
	if s := spanOf(domain.MovementDeposit); s == nil || now.Sub(s.From) < 28*24*time.Hour || s.To.Before(now.Add(-time.Second)) {
		t.Errorf("deposits read over %+v, want the last 29 days", s)
	}
	// What is not settled is read again until it is.
	if s := spanOf(domain.MovementWithdrawal); s == nil || !s.To.Equal(pending.At) {
		t.Errorf("withdrawals read over %+v, want up to the pending one", s)
	}
	// What was refused is no span and says why.
	if s := spanOf(domain.MovementAccount); s != nil {
		t.Errorf("a refused read counts as read over %+v", s)
	}
	if p := f.snapshotOf(t, id).MovementProblems; len(p) != 1 || p[domain.MovementAccount] == "" {
		t.Errorf("problems = %v", p)
	}

	r.asked, r.fails = nil, nil
	done := pending
	done.Status = domain.MovementDone
	r.movements[domain.MovementWithdrawal] = []domain.Movement{done}
	f.settle(t, now.Add(6*time.Minute))
	for _, q := range r.asked {
		switch q.Kind {
		case domain.MovementWithdrawal:
			if q.Since.After(pending.At) {
				t.Errorf("withdrawals read since %s, after the pending one", q.Since)
			}
		case domain.MovementDeposit:
			if d := now.Sub(q.Since); d > 61*time.Minute || d < 59*time.Minute {
				t.Errorf("deposits read since %s before, want the overlap of an hour", d)
			}
		}
	}
	got, _ := f.stored.ListMovements(context.Background(), "u", domain.MovementFilter{})
	if len(got) != 1 || got[0].Status != domain.MovementDone || got[0].AccountID != id {
		t.Errorf("movements = %+v, want the one, done", got)
	}
	if s := spanOf(domain.MovementWithdrawal); s.To.Before(now.Add(-time.Second)) {
		t.Errorf("withdrawals read over %+v once settled", s)
	}
	if p := f.snapshotOf(t, id).MovementProblems; len(p) != 0 {
		t.Errorf("problems = %v, want none", p)
	}
}

func TestAKeyIsCheckedAgain(t *testing.T) {
	r := &reader{err: &ccxt.Error{Type: "AuthenticationError"}}
	f := newFollower(t, map[string]*reader{"a": r}, domain.ExchangeCredential{ID: "1", UserID: "u", ExchangeID: "bybit", APIKey: "a"},
		domain.ExchangeCredential{ID: "2", UserID: "u", ExchangeID: "bybit", APIKey: "not covered"})
	now := time.Now()
	f.settle(t, now)
	if c := f.stored.Checks["1"]; c.Status != domain.KeyCheckFailed || c.Reason == "" {
		t.Errorf("check = %+v, want failed", c)
	}
	if c := f.stored.Checks["2"]; c.Status != domain.KeyCheckNotStated {
		t.Errorf("check = %+v, want not stated", c)
	}
	r.err, r.info = nil, sub()
	f.settle(t, now.Add(2*time.Minute))
	if f.stored.Checks["1"].Status != domain.KeyCheckFailed {
		t.Error("a key that failed was asked about again after two minutes")
	}
	f.settle(t, now.Add(6*time.Minute))
	if f.stored.Checks["1"].Status != domain.KeyCheckOK {
		t.Error("a key that failed was not asked about again after six minutes")
	}
}

// A venue that does not answer a wallet read holds up neither the position feed
// nor the end of the process.
func TestAStuckWalletReadHoldsNothingUp(t *testing.T) {
	stuck := &reader{info: sub(), block: make(chan struct{})}
	defer close(stuck.block)
	list, out, logs := &credentialList{}, &published{}, &logBuffer{}
	list.set(nil, domain.ExchangeCredential{ID: "1", UserID: "u", ExchangeID: "bybit", APIKey: "a"})
	c := newCollector(out, logs)
	c.userStore, c.newClient, c.reloadEvery = list, (&accounts{}).build(t), time.Millisecond
	stored := storetest.NewVenueAccounts()
	account, _ := stored.SaveVenueAccount(context.Background(), domain.VenueAccount{UserID: "u", ExchangeID: "bybit", VenueUID: "1"})
	if err := stored.CreateVenueAccountKey(context.Background(), &domain.VenueAccountKey{UserID: "u", AccountID: account.ID, APIKey: "a",
		Check: &domain.KeyCheck{Status: domain.KeyCheckOK, CheckedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	WithWallets(stored, stored)(c)
	entered := make(chan struct{}, 10)
	c.wallets.newReader = func(*slog.Logger, domain.CredentialKey) (base.AccountReader, error) {
		entered <- struct{}{}
		return stuck, nil
	}
	c.wallets.budgets = map[string]time.Duration{"bybit": time.Microsecond}
	c.wallets.timing.reload, c.wallets.timing.idle = time.Millisecond, time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	select {
	case <-entered:
	case <-time.After(waitMax):
		t.Fatal("no wallet was read")
	}
	beats := func() int { out.mu.Lock(); defer out.mu.Unlock(); return len(out.heartbeats) }
	n := beats()
	waitFor(t, "heartbeats of the position feed", func() bool { return beats() >= n+5 })
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("run: %v", err)
		}
	case <-time.After(waitMax):
		t.Fatal("Run waited for the wallet read")
	}
}

// The addresses of many coins are asked for a few chains at a time, so that a
// balance waits for none of it, and are stored when all are read. A coin that a
// plan asked about is one of them.
func TestAddressesOfManyCoinsAreReadAFewAtATime(t *testing.T) {
	read := []domain.CoinNetwork{{Coin: "BTC", Chain: "BTC"}, {Coin: "XRP", Chain: "XRP"}}
	for _, chain := range []string{"ETH", "TRX", "SOL", "APTOS", "TON", "CAVAX", "ARBI", "OP", "MATIC", "BASE", "BSC"} {
		read = append(read, domain.CoinNetwork{Coin: "LINK", Chain: chain, Contract: "0x514910771af9ca656af840dff83e8264ecf986ca"})
	}
	var held []domain.WalletAmount
	for _, coin := range []string{"LINK", "XRP"} {
		held = append(held, domain.WalletAmount{Coin: coin, Total: decimal.NewFromInt(1)})
	}
	r := &reader{info: sub(), networks: read, wallets: []domain.Wallet{base.ReadWallet("funding", held, nil)}}
	f := newFollower(t, map[string]*reader{"a": r}, domain.ExchangeCredential{ID: "1", UserID: "u", ExchangeID: "bybit", APIKey: "a"})
	if err := f.stored.WantCoin(context.Background(), "u", "BTC"); err != nil {
		t.Fatal(err)
	}
	f.settle(t, time.Now())
	r.addressed = nil
	// Once the account is read, the coins it holds are asked for too.
	f.settle(t, time.Now().Add(time.Hour))

	var asked []string
	for _, q := range r.addressed {
		var coins []string
		for coin, chains := range q.Chains {
			coins = append(coins, fmt.Sprintf("%s:%d", coin, len(chains)))
		}
		slices.Sort(coins)
		asked = append(asked, strings.Join(coins, " "))
	}
	if got := strings.Join(asked, " | "); got != "BTC:1 LINK:11 | XRP:1" {
		t.Errorf("asked for %s", got)
	}
	accounts, _ := f.stored.ListVenueAccounts(context.Background(), "u")
	if snap := f.snapshotOf(t, accounts[0].ID); len(snap.Addresses) != 3 {
		t.Errorf("addresses = %+v, want those of both requests", snap.Addresses)
	}
}

func TestDeclaredTransfersAreFollowed(t *testing.T) {
	f := newFollower(t, nil)
	f.timing.movements = 5 * time.Millisecond
	transfers := storetest.NewTransfers()
	now := time.Now().UTC()
	move := domain.Transfer{
		Coin: "USDT", Amount: decimal.NewFromInt(500), Status: domain.TransferWaiting, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		Steps: []domain.TransferStep{{N: 1, Kind: domain.TransferStepChain, From: domain.TransferEnd{AccountID: "from", ExchangeID: "binance"},
			To: domain.TransferEnd{AccountID: "to", ExchangeID: "bybit"}, Followed: true, Status: domain.StepPlanned}},
	}
	if _, err := transfers.ChangeTransfers(context.Background(), "u", func([]domain.Transfer) ([]domain.Transfer, error) {
		return []domain.Transfer{move}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.stored.SaveMovements(context.Background(), []domain.Movement{{UserID: "u", AccountID: "to", ExchangeID: "bybit",
		Kind: domain.MovementDeposit, VenueID: "d", Coin: "USDT", Amount: decimal.NewFromInt(499), Status: domain.MovementDone, At: now}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.followTransfers(ctx, transfers) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		got, err := transfers.ListTransfers(context.Background(), "u")
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Status == domain.TransferCredited {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not followed: %+v", got[0])
		}
	}
}
