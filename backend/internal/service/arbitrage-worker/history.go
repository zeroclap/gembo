package arbitrageworker

// What each funding pair has paid (issue #170). The worker keeps the stored
// funding history of every contract in memory, so that a recompute reads none
// of it from Redis: it is loaded at start, one contract is read again when
// market-data-collector says it changed, and all of it now and then, for a
// notice that was missed.

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/fundinghistory"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const (
	// reloadEvery is how often all of the history is read again. It also takes
	// up how far a coverage has come with nothing new to store, and drops what
	// is gone from the store.
	reloadEvery = 5 * time.Minute
	// resultsFor is how long a pair's result is good for with the same history:
	// it changes with time only at a whole hour or a quarter past one (see
	// fundinghistory.Paid).
	resultsFor = 15 * time.Minute
)

// FundingHistoryReader reads what market-data-collector stored of the funding
// history (issue #169). The Redis store implements it.
type FundingHistoryReader interface {
	FundingHistorySymbols(ctx context.Context, exchangeID string) ([]string, error)
	FundingHistories(ctx context.Context, exchangeID string, symbols []string) (map[string]domain.ContractFundingHistory, error)
}

// FundingHistory is the funding history of every contract, in memory. It is an
// arbitrage.PaidHistory: until a contract has been loaded, its pairs are
// incomplete, as not yet backfilled.
type FundingHistory struct {
	store     FundingHistoryReader
	redis     *goredis.Client // for the notices
	exchanges []string
	logger    *slog.Logger

	mu        sync.Mutex
	contracts map[contractKey]storedContract
	results   map[pairKey]pairResult
	version   uint64 // of the last contract stored
}

type contractKey struct{ exchange, symbol string }

type storedContract struct {
	history domain.ContractFundingHistory
	version uint64 // zero: nothing is stored
}

// pairKey is a pair in one direction.
type pairKey struct{ symbol, long, short string }

// pairInputs is all that a pair's result was worked out from, apart from the
// time.
type pairInputs struct {
	longVersion, shortVersion uint64
	longNext, shortNext       int64 // the live rates' next funding times
	longHours, shortHours     int   // and intervals
}

type pairResult struct {
	inputs pairInputs
	until  time.Time
	paid   domain.FundingPaid
}

// NewFundingHistory creates an empty one for the exchanges; Run fills it.
func NewFundingHistory(rc *goredis.Client, store FundingHistoryReader, exchangeIDs []string, logger *slog.Logger) *FundingHistory {
	return &FundingHistory{
		store:     store,
		redis:     rc,
		exchanges: exchangeIDs,
		logger:    logger,
		contracts: map[contractKey]storedContract{},
		results:   map[pairKey]pairResult{},
	}
}

// Paid is what the pair has paid as of now. It reads nothing: a pair is worked
// out again only when the history or the schedule of a leg has changed, or
// after the next quarter hour.
func (h *FundingHistory) Paid(symbol string, long, short domain.ArbitrageLeg, now time.Time) domain.FundingPaid {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.contracts[contractKey{long.ExchangeID, symbol}]
	s := h.contracts[contractKey{short.ExchangeID, symbol}]
	key := pairKey{symbol, long.ExchangeID, short.ExchangeID}
	inputs := pairInputs{
		longVersion: l.version, shortVersion: s.version,
		longNext: long.NextFundingAt.Unix(), shortNext: short.NextFundingAt.Unix(),
		longHours: long.IntervalHours, shortHours: short.IntervalHours,
	}
	if r, ok := h.results[key]; ok && r.inputs == inputs && now.Before(r.until) {
		return r.paid
	}
	paid := fundinghistory.Paid(fundinghistory.LegOf(long, l.history), fundinghistory.LegOf(short, s.history), now)
	h.results[key] = pairResult{inputs: inputs, until: now.Truncate(resultsFor).Add(resultsFor), paid: paid}
	return paid
}

// Run loads the history and keeps it as the store has it until ctx is done. A
// read that fails is logged and what is in memory stays.
func (h *FundingHistory) Run(ctx context.Context) error {
	pubsub := h.redis.PSubscribe(ctx, rediskey.FundingHistoryPubSub("*"))
	defer func() { _ = pubsub.Close() }()
	// Subscribed before the first load, so that nothing stored meanwhile is
	// missed.
	if _, err := pubsub.Receive(ctx); err != nil && ctx.Err() == nil {
		h.logger.Warn("subscribe to funding history notices failed", "error", err)
	}
	notices := pubsub.Channel()

	start := time.Now()
	contracts := h.load(ctx)
	h.logger.Info("funding history loaded", "contracts", contracts, "took", time.Since(start).Round(time.Millisecond))

	reload := time.NewTicker(reloadEvery)
	defer reload.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-reload.C:
			h.load(ctx)
		case msg, ok := <-notices:
			if !ok {
				return nil
			}
			h.notice(ctx, msg.Channel, msg.Payload)
		}
	}
}

// load reads the history of every contract and returns how many it read.
func (h *FundingHistory) load(ctx context.Context) int {
	total := 0
	for _, exchange := range h.exchanges {
		symbols, err := h.store.FundingHistorySymbols(ctx, exchange)
		var stored map[string]domain.ContractFundingHistory
		if err == nil {
			stored, err = h.store.FundingHistories(ctx, exchange, symbols)
		}
		if err != nil {
			if ctx.Err() == nil {
				h.logger.Warn("load funding history failed", "exchange", exchange, "error", err)
			}
			continue
		}
		h.replace(exchange, stored)
		total += len(stored)
	}
	return total
}

// replace makes stored all that is known of an exchange.
func (h *FundingHistory) replace(exchange string, stored map[string]domain.ContractFundingHistory) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key := range h.contracts {
		if _, ok := stored[key.symbol]; key.exchange == exchange && !ok {
			delete(h.contracts, key)
		}
	}
	for symbol, history := range stored {
		h.version++
		h.contracts[contractKey{exchange, symbol}] = storedContract{history: history, version: h.version}
	}
	// What a pair that is no longer computed had is dropped with the rest.
	clear(h.results)
}

// notice reads one contract again: the collector published its symbol.
func (h *FundingHistory) notice(ctx context.Context, channel, symbol string) {
	// gembo:<exchange>:funding_history:updates
	parts := strings.Split(channel, ":")
	if len(parts) != 4 || channel != rediskey.FundingHistoryPubSub(parts[1]) {
		return
	}
	exchange := parts[1]
	stored, err := h.store.FundingHistories(ctx, exchange, []string{symbol})
	if err != nil {
		if ctx.Err() == nil {
			h.logger.Warn("read funding history failed", "exchange", exchange, "symbol", symbol, "error", err)
		}
		return
	}
	key := contractKey{exchange, symbol}
	h.mu.Lock()
	defer h.mu.Unlock()
	history, ok := stored[symbol]
	if !ok {
		delete(h.contracts, key)
		return
	}
	h.version++
	h.contracts[key] = storedContract{history: history, version: h.version}
}
