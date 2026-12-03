package okx

import (
	"io"
	"log/slog"
	"slices"
	"strconv"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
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

// OKX's subscribe limit is per connection, so each shard's session must be an
// instance of its own, and a new one every time it is opened.
func TestEachSessionHasItsOwnInstance(t *testing.T) {
	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	var built []*ccxtpro.Okx
	c.configure = func(api *ccxtpro.Okx) { built = append(built, api) }
	id, symbol := "BTC-USDT-SWAP", "BTC/USDT:USDT"
	c.api.SetMarkets(ccxt.MarketInterfacesToList([]ccxt.MarketInterface{{Id: &id, Symbol: &symbol}}), nil)

	out := make(chan domain.Ticker)
	for range 2 {
		session := c.openSession([]string{symbol}, out)
		if len(session.Streams) != 1 {
			t.Fatalf("streams = %d, want 1", len(session.Streams))
		}
		session.Close()
	}

	if len(built) != 2 || built[0] == built[1] || built[0] == c.api || built[1] == c.api {
		t.Errorf("sessions built %d instances of their own, want 2", len(built))
	}
}
