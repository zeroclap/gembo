package ccxtutil

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"
)

// MarketLoader loads one CCXT instance's markets, once. Left to itself CCXT
// loads them in whichever call comes first, and calls running together race on
// them (issue #42). It also marks a failed first load as done, after which
// every call works without markets, so a load that returns none is forced.
type MarketLoader struct {
	mu     sync.Mutex
	loaded bool
	// contractSizes and ids are written once, by the load that succeeds, and
	// read by the ticker streams without the lock.
	contractSizes atomic.Pointer[map[string]decimal.Decimal]
	ids           atomic.Pointer[map[string]string]
}

// LoadMarketsFunc is a CCXT instance's LoadMarkets method.
type LoadMarketsFunc func(params ...any) (map[string]ccxt.MarketInterface, error)

// Load returns nil once load has returned markets, in this call or an earlier one.
func (l *MarketLoader) Load(load LoadMarketsFunc) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.loaded {
		return nil
	}
	markets, err := load()
	if err == nil && len(markets) == 0 {
		markets, err = load(true)
	}
	if err != nil {
		return fmt.Errorf("load markets: %w", err)
	}
	if len(markets) == 0 {
		return errors.New("load markets: none returned")
	}
	sizes := make(map[string]decimal.Decimal, len(markets))
	ids := make(map[string]string, len(markets))
	for symbol, m := range markets {
		if size := BaseContractSize(m); size.IsPositive() {
			sizes[symbol] = size
		}
		if id := DerefString(m.Id); id != "" {
			ids[symbol] = id
		}
	}
	l.contractSizes.Store(&sizes)
	l.ids.Store(&ids)
	l.loaded = true
	return nil
}

// ContractSize is the BaseContractSize of symbol's market. It is also zero when
// the markets are not loaded or symbol is not among them.
func (l *MarketLoader) ContractSize(symbol string) decimal.Decimal {
	sizes := l.contractSizes.Load()
	if sizes == nil {
		return decimal.Zero
	}
	return (*sizes)[symbol]
}

// ID is the venue's own ID of the contract symbol, as its market states it, for a
// stream that is named by it. It is empty when the markets are not loaded or
// symbol is not among them.
func (l *MarketLoader) ID(symbol string) string {
	ids := l.ids.Load()
	if ids == nil {
		return ""
	}
	return (*ids)[symbol]
}

// Wait calls Load until it succeeds, backing off between attempts. It reports
// false once ctx is done.
func (l *MarketLoader) Wait(ctx context.Context, logger *slog.Logger, load LoadMarketsFunc) bool {
	backoff := InitialBackoff
	for ctx.Err() == nil {
		_, err := WatchWithContext(ctx, func() (struct{}, error) {
			return struct{}{}, l.Load(load)
		})
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			break
		}
		logger.Warn("load markets error, retrying", "error", err, "backoff", backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = NextBackoff(backoff, MaxBackoff)
	}
	return false
}

// BaseContractSize is how much of the base asset one contract of m holds. It is
// zero where the market states no contract size, and for an inverse contract,
// which is an amount of the quote currency: OKX's BTC/USD:BTC is 100 USD.
func BaseContractSize(m ccxt.MarketInterface) decimal.Decimal {
	if DerefBool(m.Inverse) {
		return decimal.Zero
	}
	return FloatToDecimal(m.ContractSize)
}

// MarketID is the venue's own ID of a contract, for a request that CCXT has no
// method for. The markets must have been loaded.
func MarketID(api interface{ MarketId(symbol any) any }, symbol string) (id string, err error) {
	// CCXT panics for a symbol it does not know.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("market ID of %s: %v", symbol, r)
		}
	}()
	if p := ccxt.SafeStringPtr(api.MarketId(symbol)); p != nil && *p != "" {
		return *p, nil
	}
	return "", fmt.Errorf("market ID of %s: none", symbol)
}

// BySettle splits unified symbols into groups that settle in the same currency,
// in order of first appearance. A venue serves each of those from one WebSocket
// URL, and a CCXT instance must not hold two (issue #42).
func BySettle(symbols []string) [][]string {
	var groups [][]string
	index := make(map[string]int)
	for _, symbol := range symbols {
		_, settle, _ := strings.Cut(symbol, ":")
		i, ok := index[settle]
		if !ok {
			i = len(groups)
			index[settle] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], symbol)
	}
	return groups
}
