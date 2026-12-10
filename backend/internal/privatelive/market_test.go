package privatelive

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// passing is public data in which every one of symbols passes the rules.
func passing(symbols ...string) marketData {
	dec := decimal.RequireFromString
	one := decimal.NewFromInt(1)
	return marketData{
		venue: "bybit",
		markets: func(context.Context) ([]domain.Market, error) {
			var out []domain.Market
			for _, s := range symbols {
				out = append(out, domain.Market{
					ExchangeID: "bybit", Symbol: s, SettleAsset: "USDT", MarketType: domain.MarketTypePerpetual,
					TradingStatus: domain.TradingStatusTrading, AssetClass: domain.AssetClassCrypto,
					ContractSize: one, AmountStep: one, MinAmount: one,
					ListedAt: time.Now().AddDate(-1, 0, 0),
				})
			}
			return out, nil
		},
		tickers: func(context.Context) ([]domain.Ticker, error) {
			var out []domain.Ticker
			for _, s := range symbols {
				out = append(out, domain.Ticker{
					Symbol: s, Price: one, Bid: dec("0.9999"), Ask: dec("1.0001"), Volume24h: dec("10000000"),
				})
			}
			return out, nil
		},
		nextFunding: func(context.Context, string) (time.Time, error) { return time.Now().Add(time.Hour), nil },
		book: func(_ context.Context, s string, _ int) (base.OrderBook, error) {
			deep := dec("1000000")
			return base.OrderBook{
				Symbol: s,
				Bids:   []base.BookLevel{{Price: dec("0.9999"), Amount: deep}},
				Asks:   []base.BookLevel{{Price: dec("1.0001"), Amount: deep}},
			}, nil
		},
	}
}

// The second position has to be on another market than the first.
func TestPickLeavesOutWhatIsHeld(t *testing.T) {
	d := passing("AAA/USDT:USDT", "BBB/USDT:USDT")
	first, err := pick(context.Background(), e2eprivate.DefaultRules(), d)
	if err != nil {
		t.Fatal(err)
	}
	second, err := pick(context.Background(), e2eprivate.DefaultRules(), d, first.Symbol)
	if err != nil {
		t.Fatal(err)
	}
	if second.Symbol == first.Symbol {
		t.Errorf("picked %s twice", first.Symbol)
	}
	if _, err := pick(context.Background(), e2eprivate.DefaultRules(), d, first.Symbol, second.Symbol); err == nil {
		t.Error("picked a market when both are held")
	}
}
