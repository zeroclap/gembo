package ccxtutil

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

var oneMarket = map[string]ccxt.MarketInterface{"BTC/USDT:USDT": {}}

func TestMarketLoaderLoadsOnce(t *testing.T) {
	var loader MarketLoader
	var loads atomic.Int64
	load := func(...any) (map[string]ccxt.MarketInterface, error) {
		loads.Add(1)
		time.Sleep(10 * time.Millisecond)
		return oneMarket, nil
	}

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := loader.Load(load); err != nil {
				t.Errorf("Load: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := loads.Load(); got != 1 {
		t.Errorf("loaded %d times, want 1", got)
	}
}

// CCXT marks a failed first load as done and answers no markets and no error
// from then on; only a forced reload fetches again.
func TestMarketLoaderForcesAReloadAfterAFailure(t *testing.T) {
	var loader MarketLoader
	var forced []bool
	failed := false
	load := func(params ...any) (map[string]ccxt.MarketInterface, error) {
		reload := len(params) > 0 && params[0] == true
		forced = append(forced, reload)
		switch {
		case !failed:
			failed = true
			return nil, errors.New("timeout")
		case !reload:
			return nil, nil
		}
		return oneMarket, nil
	}

	if err := loader.Load(load); err == nil {
		t.Fatal("Load succeeded on a failed load")
	}
	if err := loader.Load(load); err != nil {
		t.Fatalf("second Load: %v", err)
	}
	if want := []bool{false, false, true}; !reflect.DeepEqual(forced, want) {
		t.Errorf("forced = %v, want %v", forced, want)
	}
}

func TestMarketLoaderRefusesNoMarkets(t *testing.T) {
	var loader MarketLoader
	err := loader.Load(func(...any) (map[string]ccxt.MarketInterface, error) { return nil, nil })
	if err == nil {
		t.Fatal("Load succeeded with no markets")
	}
}

func TestMarketLoaderWait(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var ready MarketLoader
	if !ready.Wait(context.Background(), logger, func(...any) (map[string]ccxt.MarketInterface, error) {
		return oneMarket, nil
	}) {
		t.Error("Wait = false after a successful load")
	}

	var failing MarketLoader
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if failing.Wait(ctx, logger, func(...any) (map[string]ccxt.MarketInterface, error) {
		return nil, errors.New("down")
	}) {
		t.Error("Wait = true though every load failed")
	}
}

func TestBySettle(t *testing.T) {
	got := BySettle([]string{"BTC/USDT:USDT", "BTC/USD:BTC", "ETH/USDT:USDT", "BTC/USDT", "BTC/USDC:USDC"})
	want := [][]string{
		{"BTC/USDT:USDT", "ETH/USDT:USDT"},
		{"BTC/USD:BTC"},
		{"BTC/USDT"},
		{"BTC/USDC:USDC"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("BySettle = %v, want %v", got, want)
	}
	if got := BySettle(nil); len(got) != 0 {
		t.Errorf("BySettle(nil) = %v, want none", got)
	}
}
