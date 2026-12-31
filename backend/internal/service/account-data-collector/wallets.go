package accountdatacollector

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/networks"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
	"github.com/zeroclap/gembo/internal/pkg/tracking"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
	"github.com/zeroclap/gembo/internal/store"
)

// The wallets of the accounts behind the stored keys, their networks, deposit
// addresses and movements (issue #374). It is kept apart from the position feed:
// it has clients, goroutines and request budgets of its own, and nothing it does
// or fails to do ends the collector or holds a position event up. Its clients can
// send nothing (exchanges.NewAccountReader).
//
// Each venue has one goroutine, which does one task at a time, the most pressing
// first, so that a long read of history delays a balance by one task at most.
//
// What a read finds is stored whole or not at all. A wallet that could not be
// read keeps its last amounts, the time they were read and the problem; a span of
// history counts as read only when every row of it came back.

// WithWallets makes the collector read wallets too.
func WithWallets(accounts store.VenueAccountStore, snapshots store.WalletStore) Option {
	return func(c *Collector) {
		c.wallets = &wallets{
			credentials: c.userStore.ListExchangeCredentials, accounts: accounts, snapshots: snapshots, logger: c.logger,
			newReader: exchanges.NewAccountReader, timing: defaultWalletTiming, budgets: walletBudgets,
		}
	}
}

// WithTransfers makes the collector follow the transfers users declared, through
// the movements it reads (issue #382). It takes effect with WithWallets.
func WithTransfers(transfers store.TransferStore) Option {
	return func(c *Collector) { c.transfers = transfers }
}

// followTransfers matches the open transfers with what was read, every minute.
func (w *wallets) followTransfers(ctx context.Context, transfers store.TransferStore) {
	var lastWarn time.Time
	for sleep(ctx, w.timing.movements/5) {
		users, err := transfers.UsersWithOpenTransfers(ctx)
		for _, user := range users {
			if followed := tracking.Follow(ctx, transfers, w.accounts, user, time.Now().UTC()); followed != nil {
				err = followed // the others are followed all the same
			}
		}
		if err != nil && ctx.Err() == nil && time.Since(lastWarn) >= reloadWarnEvery {
			lastWarn = time.Now()
			w.logger.Warn("follow transfers", "error", err)
		}
	}
}

type walletTiming struct {
	reload time.Duration // how often the stored keys are read
	idle   time.Duration // how long a venue with nothing to do waits

	balances, movements, addresses, networks time.Duration
	check, recheck                           time.Duration // of a key that passed, and of one that did not
	retry                                    time.Duration // of a task that failed
}

var defaultWalletTiming = walletTiming{
	reload: reloadEvery, idle: time.Second,
	balances: time.Minute, movements: 5 * time.Minute, addresses: 30 * time.Minute, networks: 10 * time.Minute,
	check: time.Hour, recheck: 5 * time.Minute, retry: time.Minute,
}

const (
	// movementLookback is how far back an account's history is read at first. OKX
	// keeps its records a month.
	movementLookback = 29 * 24 * time.Hour
	// movementOverlap is read again each time, for a row a venue lists late.
	movementOverlap = time.Hour
	// addressCoins is the most coins whose deposit addresses are read for a user.
	addressCoins = 20
	// addressChains is about the most chains asked for in one go, so that reading
	// the addresses of many coins delays no balance for long.
	addressChains = 12
)

// walletBudgets space the requests of each venue, far inside its limits, which
// the position feed and the other services share.
var walletBudgets = map[string]time.Duration{
	"aster":       2 * time.Second,
	"binance":     time.Second,
	"bybit":       500 * time.Millisecond,
	"hyperliquid": 4 * time.Second,
	"okx":         500 * time.Millisecond,
	"whitebit":    time.Second, // sends nothing: its keys are only found not to be covered
}

type wallets struct {
	credentials func(context.Context) ([]domain.ExchangeCredential, error)
	accounts    store.VenueAccountStore
	snapshots   store.WalletStore
	newReader   func(*slog.Logger, domain.CredentialKey) (base.AccountReader, error)
	logger      *slog.Logger
	timing      walletTiming
	budgets     map[string]time.Duration

	stored atomic.Pointer[inventory]
}

// inventory is what is stored of every user's keys and accounts.
type inventory struct {
	credentials []domain.ExchangeCredential
	keys        []domain.VenueAccountKey
	accounts    map[string]domain.VenueAccount // by id
	coins       map[string][]string            // whose addresses are read, by user
}

// run reads wallets until ctx is done. It returns then even if a request is still
// waiting for its answer.
func (w *wallets) run(ctx context.Context) error {
	var g errgroup.Group
	g.Go(func() error { w.follow(ctx); return nil })
	for venue := range w.budgets {
		g.Go(func() error { w.venue(venue).run(ctx); return nil })
	}
	<-ctx.Done()
	return ctx.Err()
}

// follow keeps the inventory current. While it cannot be read, the last one is
// used.
func (w *wallets) follow(ctx context.Context) {
	var lastWarn time.Time
	for {
		inv, err := w.load(ctx)
		switch {
		case err == nil:
			w.stored.Store(inv)
		case ctx.Err() == nil && time.Since(lastWarn) >= reloadWarnEvery:
			lastWarn = time.Now()
			w.logger.Warn("read the accounts whose wallets are followed: going on with those read before", "error", err)
		}
		if !sleep(ctx, w.timing.reload) {
			return
		}
	}
}

func (w *wallets) load(ctx context.Context) (*inventory, error) {
	inv := &inventory{accounts: map[string]domain.VenueAccount{}, coins: map[string][]string{}}
	var err error
	if inv.credentials, err = w.credentials(ctx); err != nil {
		return nil, err
	}
	if inv.keys, err = w.accounts.ListVenueAccountKeys(ctx, ""); err != nil {
		return nil, err
	}
	users := map[string]bool{}
	for _, c := range inv.credentials {
		users[c.UserID] = true
	}
	for _, k := range inv.keys {
		users[k.UserID] = true
	}
	for user := range users {
		accounts, err := w.accounts.ListVenueAccounts(ctx, user)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(accounts))
		for _, a := range accounts {
			inv.accounts[a.ID] = a
			ids = append(ids, a.ID)
		}
		if inv.coins[user], err = w.coinsOf(ctx, user, ids); err != nil {
			return nil, err
		}
	}
	return inv, nil
}

// coinsOf are the coins whose deposit addresses are read for a user: the
// reviewed ones, then those a plan or a transfer asked about, then those their
// accounts hold. A coin is planned to an account that does not hold it yet, so
// every account is asked for every one.
func (w *wallets) coinsOf(ctx context.Context, userID string, accountIDs []string) ([]string, error) {
	coins := slices.Clone(networks.Coins)
	add := func(more []string) {
		for _, c := range more {
			if len(coins) < addressCoins && !slices.Contains(coins, c) {
				coins = append(coins, c)
			}
		}
	}
	wanted, err := w.snapshots.WantedCoins(ctx, userID)
	if err != nil {
		return nil, err
	}
	add(wanted)
	read, err := w.snapshots.GetAccountSnapshots(ctx, accountIDs)
	if err != nil {
		return nil, err
	}
	var held []string
	for _, snap := range read {
		for _, wallet := range snap.Wallets {
			for _, a := range wallet.Amounts {
				if a.Total.IsPositive() && !slices.Contains(held, a.Coin) {
					held = append(held, a.Coin)
				}
			}
		}
	}
	slices.Sort(held)
	add(held)
	return coins, nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// venueWallets is the work of one venue. Only its own goroutine touches it.
type venueWallets struct {
	*wallets
	id      string
	pace    *pacer.Pacer
	readers map[domain.CredentialKey]base.AccountReader
	next    map[string]time.Time // when a task is due again, by its name
	told    map[string]string    // the problem last logged of a task
	seen    map[string]domain.AccountSnapshot
	chains  map[string][]string // of the last networks read
	turn    int                 // which account's key reads the networks
	// reading is, by account, the addresses read so far of those asked for.
	reading map[string]*addressRead
}

// addressRead is a read of an account's deposit addresses that is under way. It
// is stored when the last coin of it is read, so that it is stored whole.
type addressRead struct {
	task string
	left []string
	read []domain.DepositAddress
}

func (w *wallets) venue(id string) *venueWallets {
	return &venueWallets{
		wallets: w, id: id, pace: pacer.New(1, w.budgets[id]), readers: map[domain.CredentialKey]base.AccountReader{},
		next: map[string]time.Time{}, told: map[string]string{}, seen: map[string]domain.AccountSnapshot{},
		reading: map[string]*addressRead{},
	}
}

func (v *venueWallets) run(ctx context.Context) {
	ctx = pacer.With(ctx, v.pace)
	for ctx.Err() == nil {
		inv := v.stored.Load()
		if inv == nil || !v.step(ctx, inv, time.Now()) {
			if !sleep(ctx, v.timing.idle) {
				return
			}
		}
	}
}

// task is one thing to do. run returns when it is due again.
type task struct {
	name string
	run  func(ctx context.Context) (every time.Duration, err error)
}

// step does the first task that is due, and says whether there was one.
func (v *venueWallets) step(ctx context.Context, inv *inventory, now time.Time) bool {
	tasks := v.tasks(inv, now)
	names := map[string]bool{}
	for _, t := range tasks {
		names[t.name] = true
	}
	for name := range v.next {
		if !names[name] {
			delete(v.next, name)
			delete(v.told, name)
		}
	}
	for _, t := range tasks {
		if now.Before(v.next[t.name]) {
			continue
		}
		every, err := t.run(ctx)
		if ctx.Err() != nil {
			return true
		}
		v.next[t.name] = now.Add(every)
		v.tell(t.name, err)
		return true
	}
	return false
}

// tell logs a problem when it is another than the last one, and its end.
func (v *venueWallets) tell(name string, err error) {
	problem := base.ReadProblem(err)
	if problem == v.told[name] {
		return
	}
	v.told[name] = problem
	if err == nil {
		v.logger.Info("wallets: read again", "exchange", v.id, "task", name)
		return
	}
	v.logger.Warn("wallets: "+problem, "exchange", v.id, "task", name, "error", ccxtutil.RedactURLs(err.Error()))
}

// source is an account and the key it is read with.
type source struct {
	account domain.VenueAccount
	key     domain.CredentialKey
	rank    int
}

// sources picks the key of each of the venue's accounts: one that passed its
// check before another, and a read key before a trading key. An account with
// several keys is read once.
func (v *venueWallets) sources(inv *inventory) []source {
	best := map[string]source{}
	offer := func(accountID string, key domain.CredentialKey, check *domain.KeyCheck, rank int) {
		account, ok := inv.accounts[accountID]
		if !ok || key.ExchangeID != v.id {
			return
		}
		if check == nil || check.Status != domain.KeyCheckOK {
			rank += 2
		}
		if have, ok := best[accountID]; !ok || rank < have.rank {
			best[accountID] = source{account: account, key: key, rank: rank}
		}
	}
	for _, k := range inv.keys {
		offer(k.AccountID, k.Key(), k.Check, 0)
	}
	for _, c := range inv.credentials {
		offer(c.VenueAccountID, c.Key(), c.Check, 1)
	}
	out := make([]source, 0, len(best))
	for _, s := range best {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b source) int { return cmp.Compare(a.account.ID, b.account.ID) })
	return out
}

// tasks lists everything to be done for the venue, the most pressing first.
func (v *venueWallets) tasks(inv *inventory, now time.Time) []task {
	var tasks []task
	add := func(name string, run func(context.Context) (time.Duration, error)) {
		tasks = append(tasks, task{name, run})
	}
	keep := map[domain.CredentialKey]bool{}
	checker := venueaccounts.Checker{Store: v.accounts, Inspect: func(ctx context.Context, key domain.CredentialKey) (domain.KeyInfo, error) {
		r, err := v.reader(key)
		if err != nil {
			return domain.KeyInfo{}, err
		}
		return r.InspectKey(ctx)
	}}
	due := func(check *domain.KeyCheck) bool {
		if check == nil || check.Status == domain.KeyCheckUnchecked {
			return true
		}
		every := v.timing.check
		if check.Status == domain.KeyCheckFailed {
			every = v.timing.recheck
		}
		return now.Sub(check.CheckedAt) >= every
	}
	for _, c := range inv.credentials {
		if c.ExchangeID != v.id {
			continue
		}
		keep[c.Key()] = true
		if due(c.Check) {
			// The name holds when the key was changed, so that a new one is asked about
			// at once.
			add("check credential "+c.ID+" "+c.UpdatedAt.String(), func(ctx context.Context) (time.Duration, error) {
				_, cause, err := checker.Credential(ctx, c)
				return v.timing.retry, notUnavailable(cause, err)
			})
		}
	}
	for _, k := range inv.keys {
		if k.ExchangeID != v.id {
			continue
		}
		keep[k.Key()] = true
		if due(k.Check) {
			add("check read key "+k.ID, func(ctx context.Context) (time.Duration, error) {
				_, cause, err := checker.ReadKey(ctx, k)
				return v.timing.retry, notUnavailable(cause, err)
			})
		}
	}
	for key := range v.readers {
		if !keep[key] {
			delete(v.readers, key)
		}
	}

	sources := v.sources(inv)
	for _, s := range sources {
		add("balances of account "+s.account.ID, func(ctx context.Context) (time.Duration, error) { return v.timing.balances, v.readWallets(ctx, s) })
	}
	if len(sources) > 0 {
		add("networks", func(ctx context.Context) (time.Duration, error) { return v.readNetworks(ctx, sources) })
	}
	for _, s := range sources {
		// The name holds the coins, so that one newly asked about is read at once.
		coins := inv.coins[s.account.UserID]
		name := "addresses of account " + s.account.ID + " " + strings.Join(coins, ",")
		add(name, func(ctx context.Context) (time.Duration, error) {
			return v.readAddresses(ctx, inv, s, name)
		})
	}
	for _, s := range sources {
		for _, kind := range domain.MovementKinds {
			add(string(kind)+" movements of account "+s.account.ID, func(ctx context.Context) (time.Duration, error) {
				return v.readMovements(ctx, s, kind)
			})
		}
	}
	return tasks
}

// notUnavailable leaves out that a venue is not covered: it is no failure.
func notUnavailable(cause, err error) error {
	var un base.Unavailable
	if err != nil || errors.As(cause, &un) {
		return err
	}
	return cause
}

// reader is the client of a key, built once.
func (v *venueWallets) reader(key domain.CredentialKey) (base.AccountReader, error) {
	if r, ok := v.readers[key]; ok {
		return r, nil
	}
	r, err := v.newReader(v.logger, key)
	if err != nil {
		return nil, err
	}
	v.readers[key] = r
	return r, nil
}

// snapshot is what was last read of an account, from the store after a restart.
func (v *venueWallets) snapshot(ctx context.Context, a domain.VenueAccount) domain.AccountSnapshot {
	if snap, ok := v.seen[a.ID]; ok {
		return snap
	}
	stored, err := v.snapshots.GetAccountSnapshots(ctx, []string{a.ID})
	if snap, ok := stored[a.ID]; err == nil && ok {
		return snap
	}
	return domain.AccountSnapshot{AccountID: a.ID, ExchangeID: a.ExchangeID, Wallets: []domain.Wallet{}, Addresses: []domain.DepositAddress{}}
}

func (v *venueWallets) store(ctx context.Context, snap domain.AccountSnapshot) error {
	v.seen[snap.AccountID] = snap
	return v.snapshots.SetAccountSnapshot(ctx, snap)
}

func (v *venueWallets) readWallets(ctx context.Context, s source) error {
	snap := v.snapshot(ctx, s.account)
	before := map[string]domain.Wallet{}
	for _, w := range snap.Wallets {
		before[w.Name] = w
	}
	r, err := v.reader(s.key)
	if err != nil {
		return err
	}
	read := r.Wallets(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var problem error
	for i, w := range read {
		if w.Problem == "" {
			continue
		}
		problem = base.Unavailable{Reason: w.Name + " wallet: " + w.Problem}
		// The last amounts stay, with the time they are of.
		read[i].Amounts, read[i].ReadAt = before[w.Name].Amounts, before[w.Name].ReadAt
		if read[i].Amounts == nil {
			read[i].Amounts = []domain.WalletAmount{}
		}
	}
	snap.Wallets = read
	if err := v.store(ctx, snap); err != nil {
		return err
	}
	return problem
}

// readNetworks reads them with the key of one account, and of the next one when
// that fails.
func (v *venueWallets) readNetworks(ctx context.Context, sources []source) (time.Duration, error) {
	s := sources[v.turn%len(sources)]
	r, err := v.reader(s.key)
	var read []domain.CoinNetwork
	if err == nil {
		read, err = r.Networks(ctx, nil) // every coin
	}
	var un base.Unavailable
	if errors.As(err, &un) {
		return v.timing.check, nil
	}
	if err != nil {
		v.turn++
		return v.timing.retry, err
	}
	v.chains = map[string][]string{}
	for _, n := range read {
		if _, why := networks.Identify(v.id, n); why == "" {
			v.chains[n.Coin] = append(v.chains[n.Coin], n.Chain)
		}
	}
	return v.timing.networks, v.snapshots.SetVenueNetworks(ctx, domain.VenueNetworks{ExchangeID: v.id, Networks: read, ReadAt: time.Now().UTC()})
}

// readAddresses reads the next coins of an account's deposit addresses, and is
// due again at once while some are left.
func (v *venueWallets) readAddresses(ctx context.Context, inv *inventory, s source, task string) (time.Duration, error) {
	chains := v.chains
	if len(chains) == 0 {
		chains = networks.ChainsOf(v.id)
	}
	under := v.reading[s.account.ID]
	if under == nil || under.task != task {
		under = &addressRead{task: task}
		for _, coin := range inv.coins[s.account.UserID] {
			if len(chains[coin]) > 0 {
				under.left = append(under.left, coin)
			}
		}
		v.reading[s.account.ID] = under
	}
	q := base.AddressQuery{Chains: map[string][]string{}}
	asked, taken := 0, 0
	for _, coin := range under.left {
		if taken > 0 && asked+len(chains[coin]) > addressChains {
			break
		}
		q.Chains[coin] = chains[coin]
		asked, taken = asked+len(chains[coin]), taken+1
	}
	// Bybit gives a sub-account's addresses to its master account's key.
	key := s.key
	if v.id == "bybit" && s.account.Kind == domain.VenueAccountSub {
		for _, m := range v.sources(inv) {
			if m.account.UserID == s.account.UserID && m.account.VenueUID == s.account.ParentUID {
				key, q.SubUID = m.key, s.account.VenueUID
			}
		}
	}
	r, err := v.reader(key)
	var read []domain.DepositAddress
	if err == nil {
		read, err = r.Addresses(ctx, q)
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err == nil {
		under.read, under.left = append(under.read, read...), under.left[taken:]
		if len(under.left) > 0 {
			return 0, nil
		}
	}
	delete(v.reading, s.account.ID)
	snap := v.snapshot(ctx, s.account)
	snap.AddressesProblem = base.ReadProblem(err)
	if err == nil {
		all := under.read
		slices.SortFunc(all, func(a, b domain.DepositAddress) int {
			return cmp.Or(cmp.Compare(a.Coin, b.Coin), cmp.Compare(a.Chain, b.Chain), cmp.Compare(a.Address, b.Address))
		})
		now := time.Now().UTC()
		snap.Addresses, snap.AddressesReadAt = all, &now
		if all == nil {
			snap.Addresses = []domain.DepositAddress{}
		}
	}
	if stored := v.store(ctx, snap); stored != nil {
		return v.timing.retry, stored
	}
	return v.timing.addresses, notUnavailable(err, nil)
}

// readMovements reads a kind of an account's movements from where the last read
// ended.
func (v *venueWallets) readMovements(ctx context.Context, s source, kind domain.MovementKind) (time.Duration, error) {
	err := v.movementsSince(ctx, s, kind)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	snap := v.snapshot(ctx, s.account)
	if problem := base.ReadProblem(err); problem != snap.MovementProblems[kind] {
		problems := map[domain.MovementKind]string{}
		for k, p := range snap.MovementProblems {
			problems[k] = p
		}
		if delete(problems, kind); problem != "" {
			problems[kind] = problem
		}
		snap.MovementProblems = problems
		if stored := v.store(ctx, snap); stored != nil {
			return v.timing.retry, stored
		}
	}
	var un base.Unavailable
	if errors.As(err, &un) {
		return v.timing.check, nil
	}
	return v.timing.movements, err
}

func (v *venueWallets) movementsSince(ctx context.Context, s source, kind domain.MovementKind) error {
	r, err := v.reader(s.key)
	if err != nil {
		return err
	}
	spans, err := v.accounts.ListMovementSpans(ctx, s.account.UserID)
	if err != nil {
		return err
	}
	until := time.Now().UTC().Truncate(time.Millisecond)
	since := until.Add(-movementLookback)
	for _, c := range spans {
		if from := c.To.Add(-movementOverlap); c.AccountID == s.account.ID && c.Kind == kind && from.After(since) {
			since = from
		}
	}
	read, err := r.Movements(ctx, base.MovementQuery{Kind: kind, Since: since, Until: until, AccountUID: s.account.VenueUID})
	if err != nil {
		return err
	}
	// What can still change is read again until it is settled: the span ends at the
	// first such movement.
	settled := until
	for i := range read {
		read[i].UserID, read[i].AccountID, read[i].ExchangeID = s.account.UserID, s.account.ID, s.account.ExchangeID
		if !read[i].Status.Final() && read[i].At.Before(settled) {
			settled = read[i].At
		}
	}
	// The rows first: a span with rows missing would never be read again.
	if err := v.accounts.SaveMovements(ctx, read); err != nil {
		return err
	}
	if !settled.After(since) {
		return nil
	}
	return v.accounts.AddMovementSpan(ctx, domain.MovementSpan{AccountID: s.account.ID, Kind: kind, From: since, To: settled})
}
