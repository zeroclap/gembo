package redismarket

// The reads of the rolling window of funding settlements that
// market-data-collector keeps for each contract (issue #169);
// internal/store/redis says how it is written.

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

// FundingCoverage returns the coverage of each of the symbols that has one.
func (r *Reader) FundingCoverage(ctx context.Context, exchangeID string, symbols []string) (map[string]domain.FundingCoverage, error) {
	pipe := r.client.Pipeline()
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
func (r *Reader) FundingSettlements(ctx context.Context, exchangeID, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	members, err := r.client.ZRangeArgs(ctx, goredis.ZRangeArgs{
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

// HistoryBatch is how many contracts FundingHistories reads in one
// transaction, which Redis serves without doing anything else.
const HistoryBatch = 200

// FundingHistories returns what is stored of each of the symbols that has a
// coverage. A contract's coverage and settlements are read together, so that
// neither is newer than the other.
func (r *Reader) FundingHistories(ctx context.Context, exchangeID string, symbols []string) (map[string]domain.ContractFundingHistory, error) {
	out := make(map[string]domain.ContractFundingHistory, len(symbols))
	for batch := range slices.Chunk(symbols, HistoryBatch) {
		pipe := r.client.TxPipeline()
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
func (r *Reader) FundingHistorySymbols(ctx context.Context, exchangeID string) ([]string, error) {
	prefix := rediskey.FundingHistoryCoverage(exchangeID, "")
	var out []string
	keys := r.client.Scan(ctx, 0, prefix+"*", 1000).Iterator()
	for key := range keys.Vals(ctx) {
		out = append(out, strings.TrimPrefix(key, prefix))
	}
	if err := keys.Err(); err != nil {
		return nil, fmt.Errorf("list funding histories %s: %w", exchangeID, err)
	}
	// A scan may name a key twice.
	slices.Sort(out)
	return slices.Compact(out), nil
}

// FundingHistoryStatus returns a venue's status, or nil when no collector has
// reported lately.
func (r *Reader) FundingHistoryStatus(ctx context.Context, exchangeID string) (*domain.FundingHistoryStatus, error) {
	data, err := r.client.Get(ctx, rediskey.FundingHistoryStatus(exchangeID)).Bytes()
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
