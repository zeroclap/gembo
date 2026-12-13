package okx

import (
	"context"
	"io"
	"log/slog"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
)

// OKX states sizes in contracts, 0.01 BTC each: the adapter publishes base units
// (issue #174).
func TestSessionPublishesSizesInBaseUnits(t *testing.T) {
	const symbol = "BTC/USDT:USDT"
	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	id, size := "BTC-USDT-SWAP", 0.01
	c.api.SetMarkets(ccxt.MarketInterfacesToList([]ccxt.MarketInterface{
		{Id: &id, Symbol: new(symbol), ContractSize: &size},
	}), nil)
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatalf("load markets: %v", err)
	}

	out := make(chan domain.Ticker, 1)
	session := c.openSession([]string{symbol}, out)
	defer session.Close()

	session.Streams[0].Deliver(context.Background(), ccxt.Tickers{Tickers: map[string]ccxt.Ticker{symbol: {
		Symbol: new(symbol), Bid: new(47800.9), BidVolume: new(660.55), Ask: new(47801.0), AskVolume: new(536.57),
	}}})
	got := <-out
	if !got.BidQty.Valid || !got.AskQty.Valid ||
		got.BidQty.Decimal.String() != "6.6055" || got.AskQty.Decimal.String() != "5.3657" {
		t.Errorf("bid_qty %v, ask_qty %v; want 6.6055 and 5.3657", got.BidQty, got.AskQty)
	}
}
