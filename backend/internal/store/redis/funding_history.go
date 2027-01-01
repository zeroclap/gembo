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
	"fmt"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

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
