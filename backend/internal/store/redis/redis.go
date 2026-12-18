// Package redis implements the store.Store interface using Redis.
package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const tickerTTL = 60 * time.Second

// Store implements store.Store using Redis.
type Store struct {
	client *goredis.Client
}

// New creates a new Redis-backed Store.
func New(client *goredis.Client) *Store {
	return &Store{client: client}
}

// --- Markets ---

// SetMarket stores a Market and adds its symbol to the exchange's markets set.
func (s *Store) SetMarket(ctx context.Context, m domain.Market) error {
	data, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("marshal market: %w", err)
	}

	pipe := s.client.TxPipeline()
	pipe.Set(ctx, rediskey.Market(m.ExchangeID, m.Symbol), data, 0)
	pipe.SAdd(ctx, rediskey.Markets(m.ExchangeID), m.Symbol)

	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("store market %s/%s: %w", m.ExchangeID, m.Symbol, err)
	}
	return nil
}

// GetMarket retrieves a Market by exchange and symbol.
func (s *Store) GetMarket(ctx context.Context, exchangeID, symbol string) (*domain.Market, error) {
	data, err := s.client.Get(ctx, rediskey.Market(exchangeID, symbol)).Bytes()
	if err == goredis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get market %s/%s: %w", exchangeID, symbol, err)
	}

	var m domain.Market
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("unmarshal market %s/%s: %w", exchangeID, symbol, err)
	}
	return &m, nil
}

// ListMarkets returns all markets for an exchange.
func (s *Store) ListMarkets(ctx context.Context, exchangeID string) ([]domain.Market, error) {
	symbols, err := s.client.SMembers(ctx, rediskey.Markets(exchangeID)).Result()
	if err != nil {
		return nil, fmt.Errorf("list market symbols for %s: %w", exchangeID, err)
	}
	if len(symbols) == 0 {
		return nil, nil
	}

	keys := make([]string, len(symbols))
	for i, sym := range symbols {
		keys[i] = rediskey.Market(exchangeID, sym)
	}

	vals, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("mget markets for %s: %w", exchangeID, err)
	}

	markets := make([]domain.Market, 0, len(vals))
	for i, v := range vals {
		if v == nil {
			continue
		}
		raw, ok := v.(string)
		if !ok {
			continue
		}
		var m domain.Market
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, fmt.Errorf("unmarshal market %s/%s: %w", exchangeID, symbols[i], err)
		}
		markets = append(markets, m)
	}
	return markets, nil
}

// --- Tickers ---

// SetTicker stores one Ticker: SetTickers of one.
func (s *Store) SetTicker(ctx context.Context, t domain.Ticker) error {
	return s.SetTickers(ctx, []domain.Ticker{t})
}

// SetTickers stores tickers in one pipeline (issue #248). Each is stored as
// SetTicker always stored it: its key with a TTL, its symbol added to the
// exchange's set, and its payload published on the exchange's channel and on its
// own symbol's. A reader sees the same keys and messages as it would from one
// SetTicker call per ticker, in the order of tickers.
//
// The pipeline is not a transaction: the SET of a ticker is sent before the
// PUBLISH that announces it, on one connection, so whoever is told of a ticker
// finds it. A ticker that cannot be encoded is left out and named in the error,
// and the rest are stored: one bad ticker does not take its batch with it.
func (s *Store) SetTickers(ctx context.Context, tickers []domain.Ticker) error {
	if len(tickers) == 0 {
		return nil
	}
	var errs []error
	pipe := s.client.Pipeline()
	queued := 0
	for _, t := range tickers {
		data, err := json.Marshal(t)
		if err != nil {
			errs = append(errs, fmt.Errorf("marshal ticker %s/%s: %w", t.ExchangeID, t.Symbol, err))
			continue
		}
		pipe.Set(ctx, rediskey.Ticker(t.ExchangeID, t.Symbol), data, tickerTTL)
		pipe.SAdd(ctx, rediskey.Tickers(t.ExchangeID), t.Symbol)
		pipe.Publish(ctx, rediskey.TickerPubSub(t.ExchangeID), data)
		pipe.Publish(ctx, rediskey.TickerSymbolPubSub(t.ExchangeID, t.Symbol), data)
		queued++
	}
	if queued > 0 {
		if _, err := pipe.Exec(ctx); err != nil {
			errs = append(errs, fmt.Errorf("store %d tickers: %w", queued, err))
		}
	}
	return errors.Join(errs...)
}

// GetTicker retrieves a Ticker by exchange and symbol.
func (s *Store) GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error) {
	data, err := s.client.Get(ctx, rediskey.Ticker(exchangeID, symbol)).Bytes()
	if err == goredis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ticker %s/%s: %w", exchangeID, symbol, err)
	}

	var t domain.Ticker
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, fmt.Errorf("unmarshal ticker %s/%s: %w", exchangeID, symbol, err)
	}
	return &t, nil
}

// ListTickers returns all tickers for an exchange.
func (s *Store) ListTickers(ctx context.Context, exchangeID string) ([]domain.Ticker, error) {
	symbols, err := s.client.SMembers(ctx, rediskey.Tickers(exchangeID)).Result()
	if err != nil {
		return nil, fmt.Errorf("list ticker symbols for %s: %w", exchangeID, err)
	}
	if len(symbols) == 0 {
		return nil, nil
	}

	keys := make([]string, len(symbols))
	for i, sym := range symbols {
		keys[i] = rediskey.Ticker(exchangeID, sym)
	}

	vals, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("mget tickers for %s: %w", exchangeID, err)
	}

	tickers := make([]domain.Ticker, 0, len(vals))
	for i, v := range vals {
		if v == nil {
			// Ticker expired (TTL), remove stale symbol from the set.
			s.client.SRem(ctx, rediskey.Tickers(exchangeID), symbols[i])
			continue
		}
		raw, ok := v.(string)
		if !ok {
			continue
		}
		var t domain.Ticker
		if err := json.Unmarshal([]byte(raw), &t); err != nil {
			return nil, fmt.Errorf("unmarshal ticker %s/%s: %w", exchangeID, symbols[i], err)
		}
		tickers = append(tickers, t)
	}
	return tickers, nil
}

// --- Funding Rates ---

// SetFundingRate stores a FundingRate and adds its symbol to the exchange's funding set.
func (s *Store) SetFundingRate(ctx context.Context, fr domain.FundingRate) error {
	return s.SetFundingRates(ctx, []domain.FundingRate{fr})
}

// SetFundingRates stores funding rates in one pipeline (issue #248), each as
// SetFundingRate always stored it: its key, its symbol added to the exchange's
// set, and its payload published on the exchange's channel. See SetTickers for
// what the pipeline is and what a rate that cannot be encoded does.
func (s *Store) SetFundingRates(ctx context.Context, rates []domain.FundingRate) error {
	if len(rates) == 0 {
		return nil
	}
	var errs []error
	pipe := s.client.Pipeline()
	queued := 0
	for _, fr := range rates {
		data, err := json.Marshal(fr)
		if err != nil {
			errs = append(errs, fmt.Errorf("marshal funding rate %s/%s: %w", fr.ExchangeID, fr.Symbol, err))
			continue
		}
		pipe.Set(ctx, rediskey.FundingRate(fr.ExchangeID, fr.Symbol), data, 0)
		pipe.SAdd(ctx, rediskey.FundingRates(fr.ExchangeID), fr.Symbol)
		pipe.Publish(ctx, rediskey.FundingRatePubSub(fr.ExchangeID), data)
		queued++
	}
	if queued > 0 {
		if _, err := pipe.Exec(ctx); err != nil {
			errs = append(errs, fmt.Errorf("store %d funding rates: %w", queued, err))
		}
	}
	return errors.Join(errs...)
}

// GetFundingRate retrieves a FundingRate by exchange and symbol.
func (s *Store) GetFundingRate(ctx context.Context, exchangeID, symbol string) (*domain.FundingRate, error) {
	data, err := s.client.Get(ctx, rediskey.FundingRate(exchangeID, symbol)).Bytes()
	if err == goredis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get funding rate %s/%s: %w", exchangeID, symbol, err)
	}

	var fr domain.FundingRate
	if err := json.Unmarshal(data, &fr); err != nil {
		return nil, fmt.Errorf("unmarshal funding rate %s/%s: %w", exchangeID, symbol, err)
	}
	return &fr, nil
}

// ListFundingRates returns all funding rates for an exchange.
func (s *Store) ListFundingRates(ctx context.Context, exchangeID string) ([]domain.FundingRate, error) {
	symbols, err := s.client.SMembers(ctx, rediskey.FundingRates(exchangeID)).Result()
	if err != nil {
		return nil, fmt.Errorf("list funding rate symbols for %s: %w", exchangeID, err)
	}
	if len(symbols) == 0 {
		return nil, nil
	}

	keys := make([]string, len(symbols))
	for i, sym := range symbols {
		keys[i] = rediskey.FundingRate(exchangeID, sym)
	}

	vals, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("mget funding rates for %s: %w", exchangeID, err)
	}

	rates := make([]domain.FundingRate, 0, len(vals))
	for i, v := range vals {
		if v == nil {
			continue
		}
		raw, ok := v.(string)
		if !ok {
			continue
		}
		var fr domain.FundingRate
		if err := json.Unmarshal([]byte(raw), &fr); err != nil {
			return nil, fmt.Errorf("unmarshal funding rate %s/%s: %w", exchangeID, symbols[i], err)
		}
		rates = append(rates, fr)
	}
	return rates, nil
}

// --- Balances ---

// SetBalance stores a balance and adds its key to the exchange's balances set.
// Each credential has its own, so two accounts on one exchange do not overwrite
// each other's (issue #154).
func (s *Store) SetBalance(ctx context.Context, b domain.Balance) error {
	data, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("marshal balance: %w", err)
	}

	key := rediskey.UserBalance(b.UserID, b.ExchangeID, b.CredentialID, b.Currency)
	pipe := s.client.TxPipeline()
	pipe.Set(ctx, key, data, 0)
	pipe.SAdd(ctx, rediskey.UserBalances(b.UserID, b.ExchangeID), key)
	pipe.Publish(ctx, rediskey.UserBalancePubSub(b.UserID, b.ExchangeID), data)

	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("store balance %s/%s: %w", b.ExchangeID, b.Currency, err)
	}
	return nil
}

// ListBalances returns every balance stored for a user on an exchange, those of
// removed credentials too.
func (s *Store) ListBalances(ctx context.Context, userID, exchangeID string) ([]domain.Balance, error) {
	keys, err := s.client.SMembers(ctx, rediskey.UserBalances(userID, exchangeID)).Result()
	if err != nil {
		return nil, fmt.Errorf("list balance keys for %s: %w", exchangeID, err)
	}
	if len(keys) == 0 {
		return nil, nil
	}

	vals, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("mget balances for %s: %w", exchangeID, err)
	}

	balances := make([]domain.Balance, 0, len(vals))
	for i, v := range vals {
		if v == nil {
			continue
		}
		raw, ok := v.(string)
		if !ok {
			continue
		}
		var b domain.Balance
		if err := json.Unmarshal([]byte(raw), &b); err != nil {
			return nil, fmt.Errorf("unmarshal balance %s: %w", keys[i], err)
		}
		balances = append(balances, b)
	}
	return balances, nil
}

// --- Arbitrage (unified) ---

// sortedExchangeIDs returns the two exchange IDs in alphabetical order.
// This ensures a canonical key regardless of which exchange is long vs short.
func sortedExchangeIDs(a, b string) (string, string) {
	if a <= b {
		return a, b
	}
	return b, a
}

// ttlForArbitrageType returns the TTL for an arbitrage entry based on strategy.
// Spread opportunities expire faster because price spreads are more volatile.
func ttlForArbitrageType(t domain.ArbitrageType) time.Duration {
	switch t {
	case domain.ArbitrageTypeSpread:
		return 30 * time.Second
	default:
		return 120 * time.Second
	}
}

// SetArbitrage stores an Arbitrage opportunity and tracks it in the unified pairs
// set. Exchange IDs in the key are always sorted alphabetically so that a
// direction change overwrites the same key rather than creating a duplicate. It
// is a batch of one.
func (s *Store) SetArbitrage(ctx context.Context, a domain.Arbitrage) error {
	return s.WriteArbitrage(ctx, store.ArbitrageBatch{Set: []domain.Arbitrage{a}, At: a.UpdatedAt})
}

// WriteArbitrage stores and removes what the batch says in one pipeline (issue
// #250), and publishes each change on the channel of its pair.
//
// The pipeline is not a transaction: a batch is many rows, and a transaction
// would hold the server for all of them. Each row is stored before its member
// joins the set of pairs, so that a reader that sees the member finds the row; a
// reader that finds a member without one removes the member, which is how it
// clears the pair of a row that expired.
func (s *Store) WriteArbitrage(ctx context.Context, b store.ArbitrageBatch) error {
	if len(b.Set) == 0 && len(b.Remove) == 0 {
		return nil
	}
	payloads := make([][]byte, len(b.Set))
	for i, a := range b.Set {
		data, err := json.Marshal(a)
		if err != nil {
			return fmt.Errorf("marshal arbitrage %s %s %s|%s: %w", a.Type, a.Symbol, a.ExchangeA, a.ExchangeB, err)
		}
		payloads[i] = data
	}
	removed := make([][]byte, len(b.Remove))
	for i, r := range b.Remove {
		exA, exB := sortedExchangeIDs(r.ExchangeA, r.ExchangeB)
		data, err := json.Marshal(domain.ArbitrageRemoval{
			Removed: true, Type: r.Type, Symbol: r.Symbol, ExchangeA: exA, ExchangeB: exB, RemovedAt: b.At,
		})
		if err != nil {
			return fmt.Errorf("marshal removal of %s %s %s|%s: %w", r.Type, r.Symbol, exA, exB, err)
		}
		removed[i] = data
	}

	pipe := s.client.Pipeline()
	for i, a := range b.Set {
		exA, exB := sortedExchangeIDs(a.ExchangeA, a.ExchangeB)
		// Clean up any stale contra-pair member that used the opposite ordering.
		if a.ExchangeA != exA {
			pipe.Del(ctx, rediskey.ArbitragePair(string(a.Type), a.Symbol, a.ExchangeA, a.ExchangeB))
			pipe.SRem(ctx, rediskey.ArbitragePairs(), a.Symbol+"|"+string(a.Type)+"|"+a.ExchangeA+"|"+a.ExchangeB)
		}
		pipe.Set(ctx, rediskey.ArbitragePair(string(a.Type), a.Symbol, exA, exB), payloads[i], ttlForArbitrageType(a.Type))
		pipe.SAdd(ctx, rediskey.ArbitragePairs(), store.ArbitrageMember(a.Type, a.Symbol, exA, exB))
		pipe.Publish(ctx, rediskey.ArbitragePairPubSub(string(a.Type), a.Symbol, exA, exB), payloads[i])
	}
	for i, r := range b.Remove {
		exA, exB := sortedExchangeIDs(r.ExchangeA, r.ExchangeB)
		pipe.SRem(ctx, rediskey.ArbitragePairs(), store.ArbitrageMember(r.Type, r.Symbol, exA, exB))
		pipe.Del(ctx, rediskey.ArbitragePair(string(r.Type), r.Symbol, exA, exB))
		pipe.Publish(ctx, rediskey.ArbitragePairPubSub(string(r.Type), r.Symbol, exA, exB), removed[i])
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("store %d arbitrage rows and remove %d: %w", len(b.Set), len(b.Remove), err)
	}
	return nil
}

// GetArbitrage retrieves a single arbitrage opportunity by type, symbol and exchange pair.
// Exchange IDs are sorted alphabetically to match the canonical key.
// Returns nil if not found.
func (s *Store) GetArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) (*domain.Arbitrage, error) {
	exA, exB := sortedExchangeIDs(exchangeA, exchangeB)
	key := rediskey.ArbitragePair(string(arbType), symbol, exA, exB)

	data, err := s.client.Get(ctx, key).Bytes()
	if err == goredis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get arbitrage %s|%s|%s|%s: %w", arbType, symbol, exA, exB, err)
	}

	var a domain.Arbitrage
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, fmt.Errorf("unmarshal arbitrage %s|%s|%s|%s: %w", arbType, symbol, exA, exB, err)
	}
	return &a, nil
}

// ListArbitrage returns the stored opportunities of one strategy that the query
// reads (store.ArbitrageQuery). The set of pairs names every row (symbol, type
// and exchanges), so the query chooses its members first and only their keys are
// read and unmarshalled: a symbol's six rows or a page of them, not the store.
func (s *Store) ListArbitrage(ctx context.Context, q store.ArbitrageQuery) (store.ArbitragePage, error) {
	var page store.ArbitragePage
	members, err := s.client.SMembers(ctx, rediskey.ArbitragePairs()).Result()
	if err != nil {
		return page, fmt.Errorf("list arbitrage pairs: %w", err)
	}
	members, page.Next = q.Pick(members)
	if len(members) == 0 {
		return page, nil
	}

	keys := make([]string, len(members))
	for i, m := range members {
		// m is "symbol|type|exchangeA|exchangeB", which Pick has checked.
		parts := strings.SplitN(m, "|", 4)
		keys[i] = rediskey.ArbitragePair(parts[1], parts[0], parts[2], parts[3])
	}

	vals, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return page, fmt.Errorf("mget arbitrage: %w", err)
	}

	page.Rows = make([]domain.Arbitrage, 0, len(vals))
	for i, v := range vals {
		if v == nil {
			// Expired, clean up stale member.
			s.client.SRem(ctx, rediskey.ArbitragePairs(), members[i])
			continue
		}
		raw, ok := v.(string)
		if !ok {
			continue
		}
		var a domain.Arbitrage
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			return page, fmt.Errorf("unmarshal arbitrage %s: %w", members[i], err)
		}
		page.Rows = append(page.Rows, a)
	}
	return page, nil
}

// RemoveArbitrage removes a specific arbitrage pair by type, symbol and exchanges
// and announces it on the pair's channel. Exchange IDs are sorted alphabetically
// to match the canonical key format. It is a batch of one.
func (s *Store) RemoveArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) error {
	return s.WriteArbitrage(ctx, store.ArbitrageBatch{
		Remove: []store.ArbitrageRef{{Type: arbType, Symbol: symbol, ExchangeA: exchangeA, ExchangeB: exchangeB}},
		At:     time.Now().UTC(),
	})
}

// --- Admin ---

// FlushAll deletes the market data from Redis, using SCAN to avoid blocking the
// server, and returns the number of keys deleted. That is every gembo-prefixed
// key but two kinds. Keys under rediskey.AuthPrefix are the tokens that were
// logged out, and deleting one would let that token in again (issue #112). Keys
// under rediskey.UserPrefix are the users' balances and position feed
// heartbeats: without a heartbeat position-manager holds its automatic orders
// (issue #149).
//
// The coverage of each contract's funding history is deleted again once all
// else is gone. Keys go one at a time, so market-data-collector can write a
// contract in between and leave its coverage without its settlements, which
// would read as nothing paid. A coverage that lasts was written after them.
func (s *Store) FlushAll(ctx context.Context) (int64, error) {
	var deleted int64
	for _, pattern := range []string{rediskey.Prefix + ":*", rediskey.FundingHistoryCoveragePattern()} {
		iter := s.client.Scan(ctx, 0, pattern, 100).Iterator()
		for iter.Next(ctx) {
			if strings.HasPrefix(iter.Val(), rediskey.AuthPrefix) || strings.HasPrefix(iter.Val(), rediskey.UserPrefix) {
				continue
			}
			n, err := s.client.Del(ctx, iter.Val()).Result()
			if err != nil {
				return deleted, fmt.Errorf("delete key %s: %w", iter.Val(), err)
			}
			deleted += n
		}
		if err := iter.Err(); err != nil {
			return deleted, fmt.Errorf("scan keys %s: %w", pattern, err)
		}
	}
	return deleted, nil
}
