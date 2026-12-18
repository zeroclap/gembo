package kucoin

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

// An error message from KuCoin made CCXT panic on the goroutine that reads the
// socket, which ended the process (seen on 2026-12-18 with "exceed max permits
// per second" and "exceed max subscription count limitation of 400 per
// session"). Guarded, it fails the calls waiting on the connection as a
// NetworkError, which wsfeed takes as a lost connection.
func TestAnErrorMessageFailsTheConnectionNotTheProcess(t *testing.T) {
	for name, message := range map[string]map[string]any{
		"rate":     {"id": "1", "type": "error", "code": float64(509), "data": "exceed max permits per second"},
		"topics":   {"id": "2", "type": "error", "code": float64(509), "data": "exceed max subscription count limitation of 400 per session"},
		"token":    {"id": "3", "type": "error", "code": float64(401), "data": "token is expired"},
		"refusal":  {"id": "4", "result": false, "reason": "missing `symbol` for topic"},
		"no reply": {"id": "5", "type": "error"},
	} {
		t.Run(name, func(t *testing.T) {
			api := ccxtpro.NewKucoinfutures(nil)
			guardMessages(api)
			client := api.Client("wss://ws-api-futures.kucoin.com/?token=x&connectId=publicFutures")
			waiting := client.NewFuture("bidask@BTC/USDT:USDT")

			api.DerivedExchange.HandleMessage(client, message)

			select {
			case r := <-waiting.Await():
				var ccxtErr *ccxt.Error
				if !errors.As(r.Err, &ccxtErr) || ccxtErr.Type != "NetworkError" {
					t.Fatalf("waiting call got %v (%T), want a NetworkError", r.Err, r.Err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the waiting call was not failed")
			}
		})
	}
}

// Without the guard the same message panics, which is why it is there. If a
// CCXT upgrade stops this, the guard may no longer be needed.
func TestUnguardedErrorMessagePanics(t *testing.T) {
	api := ccxtpro.NewKucoinfutures(nil)
	client := api.Client("wss://ws-api-futures.kucoin.com/?token=x&connectId=publicFutures")
	defer func() {
		if recover() == nil {
			t.Error("an unguarded error message did not panic: check whether guardMessages is still needed")
		}
	}()
	api.DerivedExchange.HandleMessage(client, map[string]any{"id": "1", "type": "error", "data": "exceed max permits per second"})
}

// A message that is not an error goes through the guard untouched.
func TestTheGuardPassesOrdinaryMessages(t *testing.T) {
	api := ccxtpro.NewKucoinfutures(nil)
	guardMessages(api)
	client := api.Client("wss://ws-api-futures.kucoin.com/?token=x&connectId=publicFutures")
	api.DerivedExchange.HandleMessage(client, map[string]any{"id": "1", "type": "pong"})
	if client.LastPong == nil {
		t.Error("a pong did not reach the instance's handler")
	}
}

func TestShardsHoldAtMostShardSizeOfOneSettlement(t *testing.T) {
	var symbols []string
	for i := range 2*shardSize + 7 {
		symbols = append(symbols, fmt.Sprintf("C%d/USDT:USDT", i))
	}
	symbols = append(symbols, "BTC/USD:BTC", "ETH/USD:ETH")

	got := shards(symbols)
	var sizes []int
	var all []string
	for _, s := range got {
		sizes = append(sizes, len(s))
		all = append(all, s...)
	}
	if want := []int{shardSize, shardSize, 7, 1, 1}; !slices.Equal(sizes, want) {
		t.Errorf("shard sizes %v, want %v", sizes, want)
	}
	if !slices.Equal(all, symbols) {
		t.Error("shards do not hold every symbol once, in order")
	}
}

func TestPacerSpacesTurns(t *testing.T) {
	p := &pacer{gap: 20 * time.Millisecond}
	start := time.Now()
	for range 5 {
		p.wait()
	}
	if took := time.Since(start); took < 80*time.Millisecond {
		t.Errorf("5 turns took %s, want at least 4 gaps of 20ms", took)
	}
}

func TestBookDepthIsTheSmallestKuCoinServes(t *testing.T) {
	for limit, want := range map[int]int{1: 20, 20: 20, 21: 100, 50: 100, 100: 100, 1000: 100} {
		if got := bookDepth(limit); got != want {
			t.Errorf("bookDepth(%d) = %d, want %d", limit, got, want)
		}
	}
}

// KuCoin's funding granularity is in milliseconds; CCXT turns the usual ones
// into "<n>h". Every interval seen on 2026-12-18 (1, 4 and 8 h) must reach the
// domain.
func TestFundingIntervalFromGranularity(t *testing.T) {
	api := ccxtpro.NewKucoinfutures(nil)
	for ms, want := range map[float64]int{3_600_000: 1, 14_400_000: 4, 28_800_000: 8, 57_600_000: 16, 86_400_000: 24} {
		row := map[string]any{"symbol": "XBTUSDTM", "nextFundingRate": "0.0001", "fundingTime": float64(1797609600000), "currentGranularity": ms}
		if got := mapFundingRate(api.ParseFundingRate(row), time.Now()); got.IntervalHours != want {
			t.Errorf("granularity %v: IntervalHours = %d, want %d", ms, got.IntervalHours, want)
		}
	}
}
