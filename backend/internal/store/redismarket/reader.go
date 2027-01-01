// Package redismarket reads the market data that market-data-collector and
// arbitrage-worker keep in Redis: markets, tickers, funding rates, the funding
// history and the opportunities. It is apart from internal/store/redis, which
// embeds it and writes the same keys, so that a program that serves the public
// links these reads and nothing of balances, denylists or the flush.
//
// The one thing it changes in Redis is to remove from a set the member whose key
// has expired, as every reader of these sets has done.
package redismarket

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// Reader reads market data from Redis.
type Reader struct {
	client *goredis.Client
}

// New makes a Reader of client.
func New(client *goredis.Client) *Reader {
	return &Reader{client: client}
}

// --- Markets ---

// GetMarket retrieves a Market by exchange and symbol.
func (r *Reader) GetMarket(ctx context.Context, exchangeID, symbol string) (*domain.Market, error) {
	data, err := r.client.Get(ctx, rediskey.Market(exchangeID, symbol)).Bytes()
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
func (r *Reader) ListMarkets(ctx context.Context, exchangeID string) ([]domain.Market, error) {
	symbols, err := r.client.SMembers(ctx, rediskey.Markets(exchangeID)).Result()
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

	vals, err := r.client.MGet(ctx, keys...).Result()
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

// GetTicker retrieves a Ticker by exchange and symbol.
func (r *Reader) GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error) {
	data, err := r.client.Get(ctx, rediskey.Ticker(exchangeID, symbol)).Bytes()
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
func (r *Reader) ListTickers(ctx context.Context, exchangeID string) ([]domain.Ticker, error) {
	symbols, err := r.client.SMembers(ctx, rediskey.Tickers(exchangeID)).Result()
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

	vals, err := r.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("mget tickers for %s: %w", exchangeID, err)
	}

	tickers := make([]domain.Ticker, 0, len(vals))
	for i, v := range vals {
		if v == nil {
			// Ticker expired (TTL), remove stale symbol from the set.
			r.client.SRem(ctx, rediskey.Tickers(exchangeID), symbols[i])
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

// GetFundingRate retrieves a FundingRate by exchange and symbol.
func (r *Reader) GetFundingRate(ctx context.Context, exchangeID, symbol string) (*domain.FundingRate, error) {
	data, err := r.client.Get(ctx, rediskey.FundingRate(exchangeID, symbol)).Bytes()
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
func (r *Reader) ListFundingRates(ctx context.Context, exchangeID string) ([]domain.FundingRate, error) {
	symbols, err := r.client.SMembers(ctx, rediskey.FundingRates(exchangeID)).Result()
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

	vals, err := r.client.MGet(ctx, keys...).Result()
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

// --- Arbitrage ---

// GetArbitrage retrieves a single arbitrage opportunity by type, symbol and exchange pair.
// Exchange IDs are sorted alphabetically to match the canonical key.
// Returns nil if not found.
func (r *Reader) GetArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) (*domain.Arbitrage, error) {
	exA, exB := domain.SortedExchanges(exchangeA, exchangeB)
	key := rediskey.ArbitragePair(string(arbType), symbol, exA, exB)

	data, err := r.client.Get(ctx, key).Bytes()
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
// reads (domain.ArbitrageQuery). The set of pairs names every row (symbol, type
// and exchanges), so the query chooses its members first and only their keys are
// read and unmarshalled: a symbol's six rows or a page of them, not the store.
func (r *Reader) ListArbitrage(ctx context.Context, q domain.ArbitrageQuery) (domain.ArbitragePage, error) {
	var page domain.ArbitragePage
	members, err := r.client.SMembers(ctx, rediskey.ArbitragePairs()).Result()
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

	vals, err := r.client.MGet(ctx, keys...).Result()
	if err != nil {
		return page, fmt.Errorf("mget arbitrage: %w", err)
	}

	page.Rows = make([]domain.Arbitrage, 0, len(vals))
	for i, v := range vals {
		if v == nil {
			// Expired, clean up stale member.
			r.client.SRem(ctx, rediskey.ArbitragePairs(), members[i])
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
