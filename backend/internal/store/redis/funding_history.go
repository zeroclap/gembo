package redis

// The rolling window of funding settlements that market-data-collector keeps
// for each contract (issue #169). The venues are the system of record: every
// key here is a cache that the collector reads again when it is gone.
//
// A contract has a sorted set of its settlements, scored by settlement time in
// unix seconds, with members "<unix seconds>:<rate>", and a hash that says from
// when through when the set is complete. The two are written together by one
// script, so that a flush between them cannot leave a coverage without its
// settlements.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const (
	// fundingHistoryTTL removes the keys of a contract that is no longer read,
	// a delisted one. It is longer than the window the collector keeps.
	fundingHistoryTTL = 9 * 24 * time.Hour
	// fundingStatusTTL is how long a venue's status outlives the collector
	// that reported it.
	fundingStatusTTL = 5 * time.Minute

	maxHistoryError = 300 // bytes of an error kept in a coverage
)

// writeHistory stores a span of settlements and the coverage it gives.
//
// KEYS: the settlements, the coverage.
// ARGV: mode ("set" or "extend"), since, until, trim before, listed at (0 if
// unknown), TTL, channel, symbol, then a score and a member per settlement.
//
// "set" is a read of the whole window. "extend" adds a later span, and only to
// a coverage that reaches its start: otherwise it writes nothing and returns 0.
var writeHistory = goredis.NewScript(`
local settlements, coverage = KEYS[1], KEYS[2]
local mode, since, till = ARGV[1], tonumber(ARGV[2]), tonumber(ARGV[3])
local trim, listed, ttl = tonumber(ARGV[4]), tonumber(ARGV[5]), ARGV[6]
local before = redis.call('HMGET', coverage, 'from', 'through', 'error')
local from, through = tonumber(before[1]), tonumber(before[2])

if mode == 'extend' then
  if not through or through < since then return 0 end
  since = math.max(from, trim)
end

local changed = false
for i = 9, #ARGV, 2 do
  local old = redis.call('ZRANGEBYSCORE', settlements, ARGV[i], ARGV[i])
  if #old ~= 1 or old[1] ~= ARGV[i + 1] then
    redis.call('ZREMRANGEBYSCORE', settlements, ARGV[i], ARGV[i])
    redis.call('ZADD', settlements, ARGV[i], ARGV[i + 1])
    changed = true
  end
end
redis.call('ZREMRANGEBYSCORE', settlements, '-inf', '(' .. trim)

redis.call('DEL', coverage)
redis.call('HSET', coverage, 'from', since, 'through', till)
local newest = redis.call('ZRANGE', settlements, -1, -1, 'WITHSCORES')
if newest[2] then redis.call('HSET', coverage, 'newest', newest[2]) end
if listed > since then redis.call('HSET', coverage, 'listed_at', listed) end
redis.call('EXPIRE', settlements, ttl)
redis.call('EXPIRE', coverage, ttl)

-- Told: new or changed settlements, a first read, and the end of a failure.
if changed or not through or before[3] then
  redis.call('PUBLISH', ARGV[7], ARGV[8])
end
return 1
`)

// SetFundingHistory stores a read of the whole window: the coverage starts at
// the span's Since.
func (s *Store) SetFundingHistory(ctx context.Context, span domain.FundingHistorySpan) error {
	_, err := s.writeFundingHistory(ctx, "set", span)
	return err
}

// ExtendFundingHistory adds a read of a later span to what is stored. It
// reports false, and writes nothing, when the stored coverage does not reach
// the span's Since, or there is none: the whole window has to be read again.
func (s *Store) ExtendFundingHistory(ctx context.Context, span domain.FundingHistorySpan) (bool, error) {
	return s.writeFundingHistory(ctx, "extend", span)
}

func (s *Store) writeFundingHistory(ctx context.Context, mode string, span domain.FundingHistorySpan) (bool, error) {
	var listed int64
	if !span.ListedAt.IsZero() {
		listed = span.ListedAt.Unix()
	}
	args := []any{
		mode, span.Since.Unix(), span.Until.Unix(), span.TrimBefore.Unix(), listed,
		int(fundingHistoryTTL.Seconds()), rediskey.FundingHistoryPubSub(span.ExchangeID), span.Symbol,
	}
	for _, fs := range span.Settlements {
		at := strconv.FormatInt(fs.SettledAt.Unix(), 10)
		args = append(args, at, at+":"+fs.Rate.String())
	}
	keys := []string{
		rediskey.FundingHistory(span.ExchangeID, span.Symbol),
		rediskey.FundingHistoryCoverage(span.ExchangeID, span.Symbol),
	}
	written, err := writeHistory.Run(ctx, s.client, keys, args...).Int()
	if err != nil {
		return false, fmt.Errorf("store funding history %s/%s: %w", span.ExchangeID, span.Symbol, err)
	}
	return written == 1, nil
}

// SetFundingHistoryError records that the last read of each symbol failed. What
// is stored, and the coverage it has, stay.
func (s *Store) SetFundingHistoryError(ctx context.Context, exchangeID string, symbols []string, message string, at time.Time) error {
	if len(symbols) == 0 {
		return nil
	}
	if len(message) > maxHistoryError {
		message = strings.ToValidUTF8(message[:maxHistoryError], "")
	}
	pipe := s.client.Pipeline()
	for _, symbol := range symbols {
		key := rediskey.FundingHistoryCoverage(exchangeID, symbol)
		pipe.HSet(ctx, key, "error", message, "error_at", at.Unix())
		// Both, so that a coverage never outlives its settlements.
		pipe.Expire(ctx, key, fundingHistoryTTL)
		pipe.Expire(ctx, rediskey.FundingHistory(exchangeID, symbol), fundingHistoryTTL)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("store funding history errors %s: %w", exchangeID, err)
	}
	return nil
}

// FundingCoverage returns the coverage of each of the symbols that has one.
func (s *Store) FundingCoverage(ctx context.Context, exchangeID string, symbols []string) (map[string]domain.FundingCoverage, error) {
	pipe := s.client.Pipeline()
	cmds := make([]*goredis.MapStringStringCmd, len(symbols))
	for i, symbol := range symbols {
		cmds[i] = pipe.HGetAll(ctx, rediskey.FundingHistoryCoverage(exchangeID, symbol))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("get funding coverage %s: %w", exchangeID, err)
	}
	out := make(map[string]domain.FundingCoverage, len(symbols))
	for i, symbol := range symbols {
		fields := cmds[i].Val()
		if len(fields) == 0 {
			continue
		}
		c, err := parseCoverage(exchangeID, symbol, fields)
		if err != nil {
			return nil, fmt.Errorf("get funding coverage %s/%s: %w", exchangeID, symbol, err)
		}
		out[symbol] = c
	}
	return out, nil
}

func parseCoverage(exchangeID, symbol string, fields map[string]string) (domain.FundingCoverage, error) {
	c := domain.FundingCoverage{ExchangeID: exchangeID, Symbol: symbol, LastError: fields["error"]}
	for name, into := range map[string]*time.Time{
		"from": &c.From, "through": &c.Through, "listed_at": &c.ListedAt,
		"newest": &c.NewestSettledAt, "error_at": &c.LastErrorAt,
	} {
		text, ok := fields[name]
		if !ok {
			continue
		}
		seconds, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return c, fmt.Errorf("%s is %q: %w", name, text, err)
		}
		*into = time.Unix(seconds, 0).UTC()
	}
	return c, nil
}

// FundingSettlements returns the stored settlements of symbol from since
// through until, oldest first. It says nothing about what was not read: ask
// FundingCoverage for that.
func (s *Store) FundingSettlements(ctx context.Context, exchangeID, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	members, err := s.client.ZRangeArgs(ctx, goredis.ZRangeArgs{
		Key:     rediskey.FundingHistory(exchangeID, symbol),
		Start:   since.Unix(),
		Stop:    until.Unix(),
		ByScore: true,
	}).Result()
	if err != nil {
		return nil, fmt.Errorf("get funding settlements %s/%s: %w", exchangeID, symbol, err)
	}
	out, err := parseSettlements(exchangeID, symbol, members)
	if err != nil {
		return nil, fmt.Errorf("get funding settlements %s/%s: %w", exchangeID, symbol, err)
	}
	return out, nil
}

// parseSettlements reads the members of a contract's sorted set.
func parseSettlements(exchangeID, symbol string, members []string) ([]domain.FundingSettlement, error) {
	out := make([]domain.FundingSettlement, 0, len(members))
	for _, member := range members {
		at, rate, ok := strings.Cut(member, ":")
		seconds, errAt := strconv.ParseInt(at, 10, 64)
		paid, errRate := decimal.NewFromString(rate)
		if !ok || errAt != nil || errRate != nil {
			return nil, fmt.Errorf("%q is not a settlement", member)
		}
		out = append(out, domain.FundingSettlement{
			ExchangeID: exchangeID, Symbol: symbol, SettledAt: time.Unix(seconds, 0).UTC(), Rate: paid,
		})
	}
	return out, nil
}

// historyBatch is how many contracts FundingHistories reads in one
// transaction, which Redis serves without doing anything else.
const historyBatch = 200

// FundingHistories returns what is stored of each of the symbols that has a
// coverage. A contract's coverage and settlements are read together, so that
// neither is newer than the other.
func (s *Store) FundingHistories(ctx context.Context, exchangeID string, symbols []string) (map[string]domain.ContractFundingHistory, error) {
	out := make(map[string]domain.ContractFundingHistory, len(symbols))
	for batch := range slices.Chunk(symbols, historyBatch) {
		pipe := s.client.TxPipeline()
		coverages := make([]*goredis.MapStringStringCmd, len(batch))
		members := make([]*goredis.StringSliceCmd, len(batch))
		for i, symbol := range batch {
			coverages[i] = pipe.HGetAll(ctx, rediskey.FundingHistoryCoverage(exchangeID, symbol))
			members[i] = pipe.ZRange(ctx, rediskey.FundingHistory(exchangeID, symbol), 0, -1)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return nil, fmt.Errorf("get funding histories %s: %w", exchangeID, err)
		}
		for i, symbol := range batch {
			fields := coverages[i].Val()
			if len(fields) == 0 {
				continue
			}
			coverage, err := parseCoverage(exchangeID, symbol, fields)
			if err != nil {
				return nil, fmt.Errorf("get funding history %s/%s: %w", exchangeID, symbol, err)
			}
			settlements, err := parseSettlements(exchangeID, symbol, members[i].Val())
			if err != nil {
				return nil, fmt.Errorf("get funding history %s/%s: %w", exchangeID, symbol, err)
			}
			out[symbol] = domain.ContractFundingHistory{Coverage: coverage, Settlements: settlements}
		}
	}
	return out, nil
}

// FundingHistorySymbols returns the symbols of an exchange that have a funding
// history coverage, sorted.
func (s *Store) FundingHistorySymbols(ctx context.Context, exchangeID string) ([]string, error) {
	prefix := rediskey.FundingHistoryCoverage(exchangeID, "")
	var out []string
	iter := s.client.Scan(ctx, 0, prefix+"*", 1000).Iterator()
	for iter.Next(ctx) {
		out = append(out, strings.TrimPrefix(iter.Val(), prefix))
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("list funding histories %s: %w", exchangeID, err)
	}
	// A scan may name a key twice.
	slices.Sort(out)
	return slices.Compact(out), nil
}

// SetFundingHistoryStatus stores how far a venue's funding history has come,
// until fundingStatusTTL has passed without another.
func (s *Store) SetFundingHistoryStatus(ctx context.Context, status domain.FundingHistoryStatus) error {
	data, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("marshal funding history status: %w", err)
	}
	if err := s.client.Set(ctx, rediskey.FundingHistoryStatus(status.ExchangeID), data, fundingStatusTTL).Err(); err != nil {
		return fmt.Errorf("store funding history status %s: %w", status.ExchangeID, err)
	}
	return nil
}

// FundingHistoryStatus returns a venue's status, or nil when no collector has
// reported lately.
func (s *Store) FundingHistoryStatus(ctx context.Context, exchangeID string) (*domain.FundingHistoryStatus, error) {
	data, err := s.client.Get(ctx, rediskey.FundingHistoryStatus(exchangeID)).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get funding history status %s: %w", exchangeID, err)
	}
	var status domain.FundingHistoryStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, fmt.Errorf("unmarshal funding history status %s: %w", exchangeID, err)
	}
	return &status, nil
}
