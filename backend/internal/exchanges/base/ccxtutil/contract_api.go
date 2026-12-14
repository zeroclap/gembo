package ccxtutil

import (
	"errors"
	"fmt"
	"sync"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

const (
	// marketsReloadAfter is the soonest a contract the instance does not know
	// makes it be replaced by one with a fresh market list.
	marketsReloadAfter = 10 * time.Minute
	// marketsLoadRetry is how long a failed market load is answered with its
	// error, so that a queue of reads does not become a queue of loads.
	marketsLoadRetry = 30 * time.Second
)

// marketsAPI is the part of a CCXT instance that ContractAPI loads.
type marketsAPI interface {
	LoadMarkets(params ...any) (map[string]ccxt.MarketInterface, error)
}

// ContractAPI holds a CCXT instance that one adapter asks about single
// contracts with: their funding history, or their order books. CCXT loads an
// instance's markets once, so a contract listed later is unknown to it and
// nothing about it can be asked. Loading them again in place would race with the
// calls that use them, so the instance is replaced: when it is asked for a
// contract it does not know, a new one is built and loaded, at most once in
// marketsReloadAfter.
type ContractAPI[T marketsAPI] struct {
	// New builds an instance. It is required.
	New func() T

	mu       sync.Mutex
	api      T
	symbols  map[string]struct{} // of api; nil until one is loaded
	loadedAt time.Time
	failedAt time.Time
	err      error // of the last load, when it failed
}

// For returns an instance whose markets are loaded. symbol is the contract
// about to be read, or "" for a call that names none. A contract the venue does
// not have either is returned an instance that does not know it, whose call
// then says so.
func (h *ContractAPI[T]) For(symbol string) (T, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.symbols != nil {
		if _, known := h.symbols[symbol]; known || symbol == "" || time.Since(h.loadedAt) < marketsReloadAfter {
			return h.api, nil
		}
	}
	err := h.err
	if err == nil || time.Since(h.failedAt) >= marketsLoadRetry {
		err = h.load()
	}
	if err == nil {
		return h.api, nil
	}
	if _, known := h.symbols[symbol]; h.symbols != nil && (known || symbol == "") {
		return h.api, nil
	}
	var none T
	return none, err
}

func (h *ContractAPI[T]) load() error {
	api := h.New()
	markets, err := api.LoadMarkets()
	// CCXT marks a load that returned nothing as done: force another.
	if err == nil && len(markets) == 0 {
		markets, err = api.LoadMarkets(true)
	}
	if err == nil && len(markets) == 0 {
		err = errors.New("none returned")
	}
	if err != nil {
		h.err, h.failedAt = fmt.Errorf("load markets: %w", err), time.Now()
		return h.err
	}
	h.api, h.err, h.loadedAt = api, nil, time.Now()
	h.symbols = make(map[string]struct{}, len(markets))
	for symbol := range markets {
		h.symbols[symbol] = struct{}{}
	}
	return nil
}
