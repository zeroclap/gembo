package okx

import (
	"io"
	"log/slog"
	"slices"
	"strconv"
	"testing"
)

func TestShardSymbols(t *testing.T) {
	symbols := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "S" + strconv.Itoa(i)
		}
		return out
	}
	tests := []struct {
		name  string
		count int
		sizes []int
	}{
		{name: "none", count: 0, sizes: nil},
		{name: "one", count: 1, sizes: []int{1}},
		{name: "exactly one connection", count: maxSymbolsPerConn, sizes: []int{maxSymbolsPerConn}},
		{name: "one more than a connection", count: maxSymbolsPerConn + 1, sizes: []int{maxSymbolsPerConn, 1}},
		// The USDT perpetual count on 2026-12-01, more than OKX allows one
		// connection to subscribe to.
		{name: "all USDT perpetuals", count: 543, sizes: []int{240, 240, 63}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := symbols(tt.count)
			shards := shardSymbols(in, maxSymbolsPerConn)

			var sizes []int
			for _, s := range shards {
				sizes = append(sizes, len(s))
			}
			if !slices.Equal(sizes, tt.sizes) {
				t.Errorf("shard sizes = %v, want %v", sizes, tt.sizes)
			}
			if got := slices.Concat(shards...); !slices.Equal(got, in) {
				t.Errorf("shards hold %d symbols that differ from the %d given", len(got), len(in))
			}
		})
	}
}

// OKX rejects the 481st subscribe request on a connection (error 60014). The
// shard size must stay under that with room to resubscribe.
func TestShardSizeLeavesRoomToResubscribe(t *testing.T) {
	const okxSubscribesPerConnPerHour = 480
	if maxSymbolsPerConn > okxSubscribesPerConnPerHour/2 {
		t.Errorf("maxSymbolsPerConn = %d, want at most half of OKX's %d", maxSymbolsPerConn, okxSubscribesPerConnPerHour)
	}
}

func TestTickerConnectionsAreTrackedUntilClose(t *testing.T) {
	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))

	first, second := c.addTickerAPI(), c.addTickerAPI()
	if first == nil || second == nil {
		t.Fatal("addTickerAPI returned nil before close")
	}
	if first == c.api || second == c.api || first == second {
		t.Error("each extra connection must be its own CCXT instance")
	}
	if len(c.tickerAPIs) != 2 {
		t.Errorf("tracked %d extra connections, want 2", len(c.tickerAPIs))
	}

	c.closeAll()

	if api := c.addTickerAPI(); api != nil {
		t.Error("addTickerAPI opened a connection after close, which nothing would shut down")
	}
}
