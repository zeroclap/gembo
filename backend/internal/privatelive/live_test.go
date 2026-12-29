package privatelive

import (
	"context"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// hyperliquidCCXT answers as CCXT does for Hyperliquid: with its own symbols, and
// the volume in money alone (issue #246).
type hyperliquidCCXT struct {
	CCXT
	asked []string
}

func (f *hyperliquidCCXT) ticker(symbol string) ccxt.Ticker {
	last, bid, ask, volume := 1500.0, 1499.0, 1501.0, 3000000.0
	return ccxt.Ticker{Symbol: &symbol, Last: &last, Bid: &bid, Ask: &ask, QuoteVolume: &volume}
}

func (f *hyperliquidCCXT) FetchTickers(...ccxt.FetchTickersOptions) (ccxt.Tickers, error) {
	return ccxt.Tickers{Tickers: map[string]ccxt.Ticker{
		"ETH/USDC:USDC": f.ticker("ETH/USDC:USDC"), "PURR/USDC": f.ticker("PURR/USDC"), // a spot market
	}}, nil
}

func (f *hyperliquidCCXT) FetchTicker(symbol string, _ ...ccxt.FetchTickerOptions) (ccxt.Ticker, error) {
	f.asked = append(f.asked, symbol)
	return f.ticker(symbol), nil
}

func (f *hyperliquidCCXT) FetchFundingRate(symbol string, _ ...ccxt.FetchFundingRateOptions) (ccxt.FundingRate, error) {
	f.asked = append(f.asked, symbol)
	return ccxt.FundingRate{Symbol: &symbol}, nil
}

type hyperliquidClient struct{ Exchange }

func (hyperliquidClient) Markets(context.Context) ([]domain.Market, error) {
	return []domain.Market{{ExchangeID: "hyperliquid", Symbol: "ETH/USDT:USDT"}}, nil
}

func TestHyperliquidsPublicDataHasGembosNames(t *testing.T) {
	ctx := context.Background()
	fake := &hyperliquidCCXT{}
	a := Adapter{Client: hyperliquidClient{}, CCXT: fake}
	data := a.data("hyperliquid")
	if _, err := data.markets(ctx); err != nil {
		t.Fatal(err)
	}
	tickers, err := data.tickers(ctx)
	if err != nil || len(tickers) != 1 {
		t.Fatalf("tickers %+v, %v, want the one contract", tickers, err)
	}
	one, err := a.ticker("hyperliquid")(ctx, "ETH/USDT:USDT")
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []domain.Ticker{tickers[0], *one} {
		if got.Symbol != "ETH/USDT:USDT" || !got.Volume24h.Equal(decimal.NewFromInt(2000)) {
			t.Errorf("%s with a volume of %s, want ETH/USDT:USDT and 2000 ETH", got.Symbol, got.Volume24h)
		}
	}
	if _, err := data.nextFunding(ctx, "ETH/USDT:USDT"); err != nil {
		t.Fatal(err)
	}
	for _, symbol := range fake.asked {
		if symbol != "ETH/USDC:USDC" {
			t.Errorf("CCXT was asked for %s", symbol)
		}
	}
	if len(fake.asked) != 2 {
		t.Errorf("asked %v", fake.asked)
	}
	if got := tickerOf(ccxt.Ticker{}, "hyperliquid", "X", time.Now()); !got.Volume24h.IsZero() {
		t.Errorf("a volume of %s out of nothing", got.Volume24h)
	}
}
