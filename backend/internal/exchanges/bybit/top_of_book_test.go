package bybit

import (
	"context"
	"io"
	"log/slog"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
)

// wsClient takes what CCXT's message handler resolves.
type wsClient struct {
	ccxt.ClientInterface // the handler calls Resolve only
	got                  []any
}

func (c *wsClient) Resolve(data, _ any) any {
	c.got = append(c.got, data)
	return data
}

// Bybit sends a snapshot and then deltas that hold only what changed. CCXT
// merges them, and a delta without the sizes must keep them (issue #174).
func TestTickerSizesSurviveDeltas(t *testing.T) {
	const symbol = "BTC/USDT:USDT"
	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	id, base, quote, settle, kind := "BTCUSDT", "BTC", "USDT", "USDT", "swap"
	yes, size := true, 1.0
	c.api.SetMarkets(ccxt.MarketInterfacesToList([]ccxt.MarketInterface{{
		Id: &id, Symbol: symbol, BaseCurrency: base, QuoteCurrency: quote, Settle: &settle,
		Type: &kind, Swap: yes, Linear: &yes, Contract: yes, ContractSize: &size,
	}}), nil)
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatalf("load markets: %v", err)
	}

	out := make(chan domain.Ticker, 8)
	session := c.openSession([]string{symbol}, out)
	defer session.Close()

	// An instance that is not connected parses the frames as the session's
	// would.
	parser := ccxtpro.NewBybit(nil)
	parser.SetMarketsFromExchange(&c.api.BaseExchange)
	ws := &wsClient{}
	frame := func(kind string, ts int64, data map[string]any) {
		data["symbol"] = id
		parser.HandleTicker(ws, map[string]any{"topic": "tickers." + id, "type": kind, "ts": ts, "data": data})
	}
	frame("snapshot", 1000, map[string]any{
		"lastPrice": "100", "bid1Price": "99", "bid1Size": "2.5", "ask1Price": "101", "ask1Size": "4",
	})
	frame("delta", 2000, map[string]any{"lastPrice": "100.5"})
	frame("delta", 3000, map[string]any{"ask1Price": "102", "ask1Size": "7"})
	if len(ws.got) != 3 {
		t.Fatalf("CCXT resolved %d tickers, want 3", len(ws.got))
	}

	for i, want := range []struct{ bidQty, ask, askQty string }{
		{"2.5", "101", "4"},
		{"2.5", "101", "4"},
		{"2.5", "102", "7"},
	} {
		session.Streams[0].Deliver(context.Background(), ccxt.Tickers{
			Tickers: map[string]ccxt.Ticker{symbol: ccxt.NewTicker(ws.got[i].(map[string]any))},
		})
		got := <-out
		if !got.BidQty.Valid || !got.AskQty.Valid || got.BidQty.Decimal.String() != want.bidQty ||
			got.Ask.String() != want.ask || got.AskQty.Decimal.String() != want.askQty {
			t.Errorf("frame %d: bid_qty %v, ask %s, ask_qty %v; want %s, %s, %s",
				i, got.BidQty, got.Ask, got.AskQty, want.bidQty, want.ask, want.askQty)
		}
	}
}
