package exchanges

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/venuetest"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

// The sizes served at the best bid and ask must be the venue's own contracts, as
// its recorded reply states them, times the base asset one contract holds, as
// its recorded market states it (issue #174), with no CCXT in between. The live
// counterpart is each venue's ticker integration test.

// statedContractSize reads the base asset one contract holds from a venue's raw
// market reply. A linear Bybit, Binance, Aster or Bitget contract is one unit of
// the base asset and states no multiplier.
var statedContractSize = map[string]func(info map[string]any) (decimal.Decimal, error){
	"aster":   func(map[string]any) (decimal.Decimal, error) { return decimal.NewFromInt(1), nil },
	"binance": func(map[string]any) (decimal.Decimal, error) { return decimal.NewFromInt(1), nil },
	"bitget":  func(map[string]any) (decimal.Decimal, error) { return decimal.NewFromInt(1), nil },
	"bybit":   func(map[string]any) (decimal.Decimal, error) { return decimal.NewFromInt(1), nil },
	"gate": func(info map[string]any) (decimal.Decimal, error) {
		return rawPositive(info, "quanto_multiplier")
	},
	"htx": func(info map[string]any) (decimal.Decimal, error) {
		return rawPositive(info, "contract_size")
	},
	"hyperliquid": func(map[string]any) (decimal.Decimal, error) { return decimal.NewFromInt(1), nil },
	"kucoin": func(info map[string]any) (decimal.Decimal, error) {
		return rawPositive(info, "multiplier")
	},
	"okx": func(info map[string]any) (decimal.Decimal, error) {
		value, err := rawPositive(info, "ctVal")
		if err != nil {
			return value, err
		}
		multiplier, err := rawPositive(info, "ctMult")
		return value.Mul(multiplier), err
	},
	"whitebit": func(map[string]any) (decimal.Decimal, error) { return decimal.NewFromInt(1), nil },
}

// statedSizes are each venue's own fields of the sizes at the best bid and ask
// (venuetest.RawField paths), and the file of its recording that holds them.
var statedSizes = map[string]struct {
	bid, ask  string
	separated bool // in bids_asks.json rather than tickers.json
}{
	"aster":       {bid: "B", ask: "A", separated: true},
	"binance":     {bid: "B", ask: "A", separated: true},
	"bitget":      {bid: "bidSz", ask: "askSz"},
	"bybit":       {bid: "bid1Size", ask: "ask1Size"},
	"gate":        {bid: "B", ask: "A", separated: true},
	"htx":         {bid: "bid.1", ask: "ask.1", separated: true},
	"hyperliquid": {bid: "bbo.0.sz", ask: "bbo.1.sz", separated: true},
	"kucoin":      {bid: "data.bestBidSize", ask: "data.bestAskSize", separated: true},
	"okx":         {bid: "bidSz", ask: "askSz"},
	"whitebit":    {bid: "params.0.5", ask: "params.0.7", separated: true},
}

func TestRecordedTopOfBookSizesAreInBaseUnits(t *testing.T) {
	recorded := recordedVenues(t)
	for venue, fields := range statedSizes {
		t.Run(venue, func(t *testing.T) {
			dir := recorded[venue]
			if dir == "" {
				// internal/e2epublic requires a reason for that (recordingPending).
				t.Skip("no recording yet")
			}
			fx, err := replay.LoadVenueFixtures(venue, dir)
			if err != nil {
				t.Fatalf("load recording: %v", err)
			}
			quotes := fx.Tickers
			if fields.separated {
				quotes = fx.BidsAsks
			}
			if len(quotes) == 0 {
				t.Fatal("recording has no quotes")
			}
			served := replayedTickers(t, venue, dir, quotes)
			for symbol, raw := range quotes {
				got := served[symbol]
				info, ok := raw.Info.(map[string]any)
				if !ok {
					t.Fatalf("%s: recorded quote has no info", symbol)
				}
				marketInfo, ok := fx.Markets[symbol].Info.(map[string]any)
				if !ok {
					t.Fatalf("%s: recorded market has no info", symbol)
				}
				contractSize, err := statedContractSize[venue](marketInfo)
				if err != nil {
					t.Fatalf("%s: %v", symbol, err)
				}
				for _, side := range []struct {
					name, field string
					qty         decimal.NullDecimal
				}{{"bid_qty", fields.bid, got.BidQty}, {"ask_qty", fields.ask, got.AskQty}} {
					value, _ := venuetest.RawField(info, side.field)
					contracts, err := decimal.NewFromString(fmt.Sprint(value))
					if err != nil {
						t.Fatalf("%s: raw %q is %v: %v", symbol, side.field, value, err)
					}
					if want := contracts.Mul(contractSize); !side.qty.Valid || !side.qty.Decimal.Equal(want) {
						t.Errorf("%s: %s = %v, the venue states %s contracts of %s, %s", symbol, side.name, side.qty, contracts, contractSize, want)
					}
				}
				if err := venuetest.CheckTopOfBookValue(got); err != nil {
					t.Error(err)
				}
				if err := venuetest.CheckTopOfBookSizes(venue, raw, got, contractSize); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// replayedTickers is one ticker per symbol of want, as replay serves it.
func replayedTickers(t *testing.T, venue, dir string, want map[string]ccxt.Ticker) map[string]domain.Ticker {
	t.Helper()
	c, err := replay.New(slog.New(slog.NewTextHandler(io.Discard, nil)), venue, dir)
	if err != nil {
		t.Fatal(err)
	}
	symbols := make([]string, 0, len(want))
	for symbol := range want {
		symbols = append(symbols, symbol)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Tickers(ctx, symbols)
	if err != nil {
		t.Fatal(err)
	}
	served := make(map[string]domain.Ticker, len(symbols))
	for len(served) < len(symbols) {
		tk := <-ch
		served[tk.Symbol] = tk
	}
	return served
}
