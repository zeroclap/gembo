package marketdatacollector

// The rolling window of funding settlements of every USDT perpetual (issue
// #169). The venues are the system of record: what is stored is read from them
// again whenever it is missing.
//
// One goroutine per venue reads one contract at a time, so that a venue is
// never asked by two reads at once:
//
//   - every contract is read when it is first tracked, and again when its
//     coverage has gone from the store (a flush, a Redis restart);
//   - then 30 to 90 seconds after each of its funding times, as the live rate
//     states them, and at least every maxHistoryAge;
//   - a venue with one call for every contract (Binance) is asked with it each
//     hour instead, and for the first read when many contracts wait for theirs.
//
// Each request waits for its turn on the venue's budget, and a refusal pauses
// the venue. Nothing here stops the collector: a read that fails is recorded
// against its contract and tried again.

import (
	"context"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

const (
	// historyWindow is the rolling window kept (issue #167). historyMargin is
	// read and kept beyond it: what a pair paid is also counted in whole 8 h
	// buckets (issue #170), which start up to 8 h before the window, and the
	// window is still there some hours after a read.
	historyWindow = 7 * 24 * time.Hour
	historyMargin = 16 * time.Hour
	historySpan   = historyWindow + historyMargin

	// A settlement is asked for this long after its funding time, at random in
	// the range, so that the venue has published it and contracts that settle
	// together are not all asked for at once.
	settleDelayMin = 30 * time.Second
	settleDelayMax = 90 * time.Second
	// One that was not there is asked for again, each time later.
	lateDelay   = 2 * time.Minute
	lateRetries = 3
	// maxHistoryAge reads again a contract whose next funding time is unknown.
	// It is past the usual longest interval, 8 hours, so that a contract whose
	// funding times are known is read after them and not on top of them.
	maxHistoryAge = 8*time.Hour + 30*time.Minute

	// allOverlap is how far before the end of the last one the hourly read of
	// every contract starts, for a settlement published late.
	allOverlap = 2 * time.Hour
	// bulkThreshold is how many contracts must wait for their first read for
	// the call for every contract to be cheaper than one each: it takes about
	// this many requests for the window.
	bulkThreshold = 30

	errorBackoff      = time.Minute
	maxErrorBackoff   = time.Hour
	refusalBackoff    = 10 * time.Second
	maxRefusalBackoff = 10 * time.Minute

	historyCheckEvery = 10 * time.Second
	historyLogEvery   = 5 * time.Minute
	// overdueAfter is when a read that is due counts as late in the log.
	overdueAfter = 5 * time.Minute
)

// historyBudgets is how often each venue's funding history is asked for: 30 %
// of the documented limit, so that the collector's other calls from the same
// address keep their room. A venue with a history reader and no entry is asked
// once a second.
var historyBudgets = map[string]struct {
	requests int
	per      time.Duration
}{
	"aster":   {60, 5 * time.Second},  // 2,400 weight a minute, 1 a call
	"bybit":   {180, 5 * time.Second}, // 600 in 5 s
	"binance": {150, 5 * time.Minute}, // 500 in 5 min, shared with fundingInfo
	"bitget":  {6, time.Second},       // 20 a second
	"okx":     {3, 2 * time.Second},   // 10 in 2 s
	"gate":    {60, 10 * time.Second}, // 200 in 10 s
	"htx":     {72, 3 * time.Second},  // 240 in 3 s, shared with the funding rates
	// 1,200 weight a minute, and a call weighs 20 and more for every 20 rows it
	// returns (the venue does not state how much more: taken as 1). A read here
	// holds at most the window's 184 hourly settlements, so about 30, and 30 % of
	// the limit is 12 reads a minute. None of it is measured.
	"hyperliquid": {12, time.Minute},
	"kucoin":      {120, 30 * time.Second}, // 400 in 30 s: 2,000 weight, 5 a page
	"whitebit":    {600, 10 * time.Second}, // 2,000 in 10 s (documented, issue #337)
}

// HistoryStore keeps the funding history the collector reads. The Redis store
// implements it.
type HistoryStore interface {
	SetFundingHistory(ctx context.Context, span domain.FundingHistorySpan) error
	ExtendFundingHistory(ctx context.Context, span domain.FundingHistorySpan) (bool, error)
	SetFundingHistoryError(ctx context.Context, exchangeID string, symbols []string, message string, at time.Time) error
	FundingCoverage(ctx context.Context, exchangeID string, symbols []string) (map[string]domain.FundingCoverage, error)
	SetFundingHistoryStatus(ctx context.Context, status domain.FundingHistoryStatus) error
}

// WithFundingHistory keeps, in hs, the last week of funding settlements of
// every USDT perpetual of each venue whose adapter reads them.
func WithFundingHistory(hs HistoryStore) Option {
	return func(c *Collector) { c.history = hs }
}

// historyContract is what the loop knows of one contract.
type historyContract struct {
	listedAt time.Time
	due      time.Time // when it is next read; zero: nothing is waiting
	read     bool      // this run has read it, and the store still has that
	single   bool      // the call for every contract did not have it
	seen     time.Time // the latest next funding time of its live rate
	pending  time.Time // the earliest funding time still to be read; zero if none
	late     int       // reads after pending that did not have it
	failures int       // reads in a row that failed
}

// historyKeeper keeps one venue's funding history. Its methods take nil, for a
// venue whose history is not kept.
type historyKeeper struct {
	exchange string
	reader   base.FundingHistoryReader
	all      base.AllFundingHistoryReader // nil where the venue has no such call
	store    HistoryStore
	budget   *pacer.Pacer
	logger   *slog.Logger
	delay    func() time.Duration // from a funding time to asking for it
	wake     chan struct{}

	// mu guards everything below. It is not held across a call to the venue or
	// the store.
	mu        sync.Mutex
	contracts map[string]*historyContract // nil until the markets are known
	nextCheck time.Time                   // of the stored coverage

	allDue      time.Time // the next hourly read of every contract
	allThrough  time.Time // where the last one ended
	allRetryAt  time.Time // of the first read of many, after it failed
	allFailures int

	pausedUntil time.Time // after a refusal
	pause       time.Duration
	refusals    int

	backlogSince time.Time // when contracts began to wait for their first read
	nextLog      time.Time
}

func newHistoryKeeper(exchange string, reader base.FundingHistoryReader, store HistoryStore, logger *slog.Logger) *historyKeeper {
	budget, ok := historyBudgets[exchange]
	if !ok {
		budget.requests, budget.per = 1, time.Second
	}
	all, _ := reader.(base.AllFundingHistoryReader)
	return &historyKeeper{
		exchange: exchange,
		reader:   reader,
		all:      all,
		store:    store,
		budget:   pacer.New(budget.requests, budget.per),
		logger:   logger.With("exchange", exchange),
		delay: func() time.Duration {
			return settleDelayMin + rand.N(settleDelayMax-settleDelayMin)
		},
		wake: make(chan struct{}, 1),
	}
}

// historyTracked reports whether a market's funding history is kept: a linear
// perpetual that can still pay, settled in the asset its venue's contracts are
// collected in (USDT, or USDC on Hyperliquid).
func historyTracked(m domain.Market) bool {
	return m.MarketType == domain.MarketTypePerpetual && m.Linear() &&
		m.SettleAsset == ccxtutil.SettleAssetOf(m.ExchangeID) &&
		m.TradingStatus != domain.TradingStatusNotTrading
}

// setMarkets takes the venue's markets as the collector tracks them now.
func (k *historyKeeper) setMarkets(markets []domain.Market) {
	if k == nil {
		return
	}
	now := time.Now().UTC()
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.contracts == nil {
		k.contracts = map[string]*historyContract{}
		k.allThrough = now
		k.allDue = nextHour(now).Add(k.delay())
	}
	tracked := make(map[string]bool, len(markets))
	changed := false
	for _, m := range markets {
		if !historyTracked(m) {
			continue
		}
		tracked[m.Symbol] = true
		c, ok := k.contracts[m.Symbol]
		if !ok {
			c = &historyContract{due: now}
			k.contracts[m.Symbol] = c
			changed = true
		}
		c.listedAt = m.ListedAt
	}
	for symbol := range k.contracts {
		if !tracked[symbol] {
			delete(k.contracts, symbol)
			changed = true
		}
	}
	if changed {
		k.nextCheck = now
		k.signal()
	}
}

// observe takes a live funding rate, for the time its contract next settles.
func (k *historyKeeper) observe(fr domain.FundingRate) {
	// The venue with one call for every contract is read with it each hour.
	if k == nil || k.all != nil || fr.NextFundingTime.IsZero() {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	c := k.contracts[fr.Symbol]
	if c == nil || fr.NextFundingTime.Equal(c.seen) {
		return
	}
	c.seen = fr.NextFundingTime
	// An earlier funding time that is still to be read stays: the later one
	// follows it. An earlier one than that is a shortened interval.
	if !c.pending.IsZero() && !fr.NextFundingTime.Before(c.pending) {
		return
	}
	c.pending, c.late = fr.NextFundingTime, 0
	at := fr.NextFundingTime
	if now := time.Now(); at.Before(now) {
		at = now
	}
	if due := at.Add(k.delay()); c.due.IsZero() || due.Before(c.due) {
		c.due = due
		k.signal()
	}
}

func (k *historyKeeper) signal() {
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// run reads the venue's history until ctx is done. It returns nothing: a
// failure here never stops the tickers or the funding rates.
func (k *historyKeeper) run(ctx context.Context) {
	ctx = pacer.With(ctx, k.budget)
	for ctx.Err() == nil {
		k.checkIfDue(ctx)
		job, wait := k.next(time.Now())
		if job != nil {
			job(ctx)
			k.checkWhenCaughtUp()
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-k.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// next is the read that is due now, or else how long until something is.
func (k *historyKeeper) next(now time.Time) (func(context.Context), time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()

	wait := historyCheckEvery
	until := func(t time.Time) {
		if d := t.Sub(now); d > 0 && d < wait {
			wait = d
		}
	}
	until(k.nextCheck)
	if k.contracts == nil {
		return nil, wait
	}
	if now.Before(k.pausedUntil) {
		until(k.pausedUntil)
		return nil, wait
	}

	// Many contracts waiting for their first read are read together, where the
	// venue can: until that succeeds they are not asked for one by one.
	bulk := func(c *historyContract) bool { return k.all != nil && !c.read && !c.single }
	waiting := 0
	for _, c := range k.contracts {
		if bulk(c) && !c.due.IsZero() && !c.due.After(now) {
			waiting++
		}
	}
	together := waiting > bulkThreshold
	if together {
		if !now.Before(k.allRetryAt) {
			return func(ctx context.Context) { k.readAll(ctx, true) }, 0
		}
		until(k.allRetryAt)
	}
	if k.all != nil {
		if !k.allDue.After(now) {
			return func(ctx context.Context) { k.readAll(ctx, false) }, 0
		}
		until(k.allDue)
	}

	var symbol string
	var first time.Time
	for s, c := range k.contracts {
		switch {
		case c.due.IsZero() || (together && bulk(c)):
		case c.due.After(now):
			until(c.due)
		case symbol == "" || c.due.Before(first) || (c.due.Equal(first) && s < symbol):
			symbol, first = s, c.due
		}
	}
	if symbol == "" {
		return nil, wait
	}
	return func(ctx context.Context) { k.read(ctx, symbol) }, 0
}

// read reads the whole window of one contract.
func (k *historyKeeper) read(ctx context.Context, symbol string) {
	now := time.Now().UTC()
	span, ok := k.span(symbol, now.Add(-historySpan), now)
	if !ok {
		return
	}
	rows, err := k.reader.FundingSettlements(ctx, symbol, span.Since, span.Until)
	if err == nil {
		span.Settlements = rows
		err = k.store.SetFundingHistory(ctx, span)
	}
	switch {
	case ctx.Err() != nil:
	case ccxtutil.IsRefusal(err):
		k.refused(err)
	case err != nil:
		k.failed(ctx, symbol, err)
	default:
		k.succeeded(symbol, now, rows)
	}
}

// readAll reads every contract with the one call: the whole window when first
// is set, and otherwise what is new since the last such read.
func (k *historyKeeper) readAll(ctx context.Context, first bool) {
	now := time.Now().UTC()
	k.mu.Lock()
	since := k.allThrough.Add(-allOverlap)
	if oldest := now.Add(-historySpan); first || since.Before(oldest) {
		first, since = true, oldest
	}
	k.mu.Unlock()

	rows, err := k.all.AllFundingSettlements(ctx, since, now)
	switch {
	case ctx.Err() != nil:
		return
	case ccxtutil.IsRefusal(err):
		k.refused(err)
		return
	case err != nil:
		k.allFailed(ctx, first, err)
		return
	}

	paid := map[string][]domain.FundingSettlement{}
	for _, row := range rows {
		paid[row.Symbol] = append(paid[row.Symbol], row)
	}
	k.mu.Lock()
	k.pause, k.allFailures, k.allRetryAt = 0, 0, time.Time{}
	k.allThrough, k.allDue = now, nextHour(now).Add(k.delay())
	symbols := slices.Sorted(maps.Keys(k.contracts))
	read := make(map[string]bool, len(symbols))
	for _, symbol := range symbols {
		read[symbol] = k.contracts[symbol].read
	}
	k.mu.Unlock()

	for _, symbol := range symbols {
		span, ok := k.span(symbol, since, now)
		if !ok {
			continue
		}
		span.Settlements = paid[symbol]
		// Nothing known of a contract that the answer does not name and that
		// was not read before: it may not be in the adapter's market list yet.
		if !read[symbol] && (!first || len(span.Settlements) == 0) {
			if first {
				k.update(symbol, func(c *historyContract) { c.single = true })
			}
			continue
		}
		extended := true
		var err error
		if first && len(span.Settlements) > 0 {
			err = k.store.SetFundingHistory(ctx, span)
		} else {
			extended, err = k.store.ExtendFundingHistory(ctx, span)
		}
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			k.failed(ctx, symbol, err)
		case !extended:
			// What is stored does not reach this far: it is read again in full,
			// with the others if there are many, as after a flush.
			k.update(symbol, func(c *historyContract) { c.read, c.single, c.due = false, false, now })
		default:
			k.succeeded(symbol, now, span.Settlements)
		}
	}
}

// span is a read of symbol from since through until, if it is still tracked.
func (k *historyKeeper) span(symbol string, since, until time.Time) (domain.FundingHistorySpan, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	c := k.contracts[symbol]
	if c == nil {
		return domain.FundingHistorySpan{}, false
	}
	return domain.FundingHistorySpan{
		ExchangeID: k.exchange, Symbol: symbol,
		Since: since, Until: until,
		ListedAt:   c.listedAt,
		TrimBefore: until.Add(-historySpan),
	}, true
}

func (k *historyKeeper) update(symbol string, change func(*historyContract)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if c := k.contracts[symbol]; c != nil {
		change(c)
	}
}

// succeeded plans the next read of a contract read at the time at.
func (k *historyKeeper) succeeded(symbol string, at time.Time, rows []domain.FundingSettlement) {
	k.update(symbol, func(c *historyContract) {
		k.pause = 0
		c.read, c.failures, c.due = true, 0, time.Time{}
		if k.all != nil {
			return
		}
		if !c.pending.IsZero() {
			// Read before the settlement could be there: that read is to come.
			if at.Before(c.pending.Add(settleDelayMin)) {
				c.due = c.pending.Add(k.delay())
				return
			}
			// Not there yet: it is asked for again.
			if c.late < lateRetries && !settledSince(rows, c.pending.Add(-time.Minute)) {
				c.due = at.Add(time.Duration(float64(lateDelay) * math.Pow(math.Phi, float64(c.late))))
				c.late++
				return
			}
			c.pending, c.late = time.Time{}, 0
		}
		if c.seen.After(at) {
			c.pending, c.due = c.seen, c.seen.Add(k.delay())
		} else {
			c.due = at.Add(maxHistoryAge)
		}
	})
}

func settledSince(rows []domain.FundingSettlement, t time.Time) bool {
	return slices.ContainsFunc(rows, func(s domain.FundingSettlement) bool { return !s.SettledAt.Before(t) })
}

// refused pauses the venue: a refusal is of the address, not of one contract.
func (k *historyKeeper) refused(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.pause = max(refusalBackoff, ccxtutil.NextBackoff(k.pause, maxRefusalBackoff))
	k.pausedUntil = time.Now().Add(k.pause)
	k.refusals++
	k.logger.Warn("funding history refused, backing off", "error", err, "backoff", k.pause)
}

// failed records a read of one contract that did not succeed.
func (k *historyKeeper) failed(ctx context.Context, symbol string, err error) {
	now := time.Now().UTC()
	k.update(symbol, func(c *historyContract) {
		c.failures++
		backoff := backoffAfter(c.failures)
		c.due = now.Add(backoff)
		// The first failure of a row is worth a line; the retries are not.
		level := slog.LevelDebug
		if c.failures == 1 {
			level = slog.LevelWarn
		}
		k.logger.Log(ctx, level, "funding history read failed", "symbol", symbol, "error", err, "backoff", backoff)
	})
	if err := k.store.SetFundingHistoryError(ctx, k.exchange, []string{symbol}, err.Error(), now); err != nil {
		k.logger.Debug("store funding history error failed", "symbol", symbol, "error", err)
	}
}

// allFailed records a read of every contract that did not succeed, against
// each contract it was for.
func (k *historyKeeper) allFailed(ctx context.Context, first bool, err error) {
	now := time.Now().UTC()
	k.mu.Lock()
	k.allFailures++
	backoff := backoffAfter(k.allFailures)
	if first {
		k.allRetryAt = now.Add(backoff)
	}
	// An hourly one that failed, or that had to read the window, waits too.
	if !k.allDue.After(now) {
		k.allDue = now.Add(backoff)
	}
	var symbols []string
	for symbol, c := range k.contracts {
		if c.read || (first && !c.single) {
			symbols = append(symbols, symbol)
		}
	}
	k.mu.Unlock()

	k.logger.Warn("funding history of every contract failed", "contracts", len(symbols), "error", err, "backoff", backoff)
	if err := k.store.SetFundingHistoryError(ctx, k.exchange, symbols, err.Error(), now); err != nil {
		k.logger.Warn("store funding history errors failed", "error", err)
	}
}

func backoffAfter(failures int) time.Duration {
	backoff := errorBackoff
	for i := 1; i < failures && backoff < maxErrorBackoff; i++ {
		backoff = ccxtutil.NextBackoff(backoff, maxErrorBackoff)
	}
	return backoff
}

// checkWhenCaughtUp brings the next check forward once nothing waits for its
// first read, so that the status says so at once.
func (k *historyKeeper) checkWhenCaughtUp() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.backlogSince.IsZero() {
		return
	}
	for _, c := range k.contracts {
		if !c.read && c.failures == 0 {
			return
		}
	}
	k.nextCheck = time.Now()
}

// checkIfDue compares what the store holds with what has been read, plans a
// read of what has gone, and reports the venue's status.
func (k *historyKeeper) checkIfDue(ctx context.Context) {
	k.mu.Lock()
	if k.contracts == nil || time.Now().Before(k.nextCheck) {
		k.mu.Unlock()
		return
	}
	k.nextCheck = time.Now().Add(historyCheckEvery)
	symbols := slices.Sorted(maps.Keys(k.contracts))
	k.mu.Unlock()

	coverage, err := k.store.FundingCoverage(ctx, k.exchange, symbols)
	if err != nil {
		if ctx.Err() == nil {
			k.logger.Warn("read funding coverage failed", "error", err)
		}
		return
	}

	now := time.Now().UTC()
	k.mu.Lock()
	status := domain.FundingHistoryStatus{ExchangeID: k.exchange, UpdatedAt: now}
	overdue := 0
	for _, symbol := range symbols {
		c := k.contracts[symbol]
		if c == nil {
			continue
		}
		stored := coverage[symbol]
		if c.read && stored.Through.IsZero() {
			// Flushed, or Redis restarted: it is read again.
			*c = historyContract{listedAt: c.listedAt, seen: c.seen, due: now}
		}
		status.Tracked++
		switch {
		case stored.LastError != "":
			status.Errors++
		case c.read:
			status.Complete++
		default:
			status.Pending++
		}
		if stored.NewestSettledAt.After(status.NewestSettlementAt) {
			status.NewestSettlementAt = stored.NewestSettledAt
		}
		if !c.due.IsZero() && now.Sub(c.due) > overdueAfter {
			overdue++
		}
	}
	k.logStatus(status, overdue)
	k.mu.Unlock()

	if err := k.store.SetFundingHistoryStatus(ctx, status); err != nil && ctx.Err() == nil {
		k.logger.Warn("store funding history status failed", "error", err)
	}
}

// logStatus says when a backfill starts and ends, and now and then how the
// venue is doing. k.mu is held.
func (k *historyKeeper) logStatus(status domain.FundingHistoryStatus, overdue int) {
	switch {
	case status.Pending > 0 && k.backlogSince.IsZero():
		k.backlogSince = status.UpdatedAt
		k.logger.Info("funding history backfill started", "contracts", status.Pending)
	case status.Pending == 0 && !k.backlogSince.IsZero():
		k.logger.Info("funding history backfilled", "contracts", status.Complete, "errors", status.Errors,
			"took", status.UpdatedAt.Sub(k.backlogSince).Round(time.Second))
		k.backlogSince = time.Time{}
	}
	if status.UpdatedAt.Before(k.nextLog) {
		return
	}
	k.nextLog = status.UpdatedAt.Add(historyLogEvery)
	k.logger.Info("funding history", "tracked", status.Tracked, "complete", status.Complete,
		"pending", status.Pending, "errors", status.Errors, "overdue", overdue, "refusals", k.refusals)
}

func nextHour(t time.Time) time.Time { return t.Truncate(time.Hour).Add(time.Hour) }
