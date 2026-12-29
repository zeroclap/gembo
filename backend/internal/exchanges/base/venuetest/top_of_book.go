package venuetest

import (
	"fmt"
	"strconv"
	"strings"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// The value resting at the best bid or ask of BTC and ETH is within these on
// every venue: the smallest order is worth a few dollars, and no venue holds
// tens of millions at one price. A size in contracts read as base units is 100
// times too large on OKX and 10,000 times on Gate.
var (
	MinTopOfBookUSD = decimal.NewFromInt(1)
	MaxTopOfBookUSD = decimal.NewFromInt(50_000_000)
)

// topOfBookFields are each venue's own names for the sizes at the best bid and
// ask, in contracts, as RawField paths: KuCoin's are inside the message's data,
// and HTX's and Hyperliquid's are in a list.
var topOfBookFields = map[string][2]string{
	"aster":       {"B", "A"},
	"binance":     {"B", "A"},
	"bitget":      {"bidSz", "askSz"},
	"bybit":       {"bid1Size", "ask1Size"},
	"gate":        {"B", "A"},
	"htx":         {"bid.1", "ask.1"},
	"hyperliquid": {"bbo.0.sz", "bbo.1.sz"},
	"kucoin":      {"data.bestBidSize", "data.bestAskSize"},
	"okx":         {"bidSz", "askSz"},
	// A row of the bookTicker stream is a list: its sixth value is the size at
	// the best bid and its eighth the size at the best ask.
	"whitebit": {"params.0.5", "params.0.7"},
}

// RawField is the value at path in a venue's raw reply: a key, or keys joined
// by dots for a value inside an object or, by its index, a list. It reports false where there is none.
func RawField(info map[string]any, path string) (any, bool) {
	var value any = info
	for key := range strings.SplitSeq(path, ".") {
		switch holder := value.(type) {
		case map[string]any:
			var ok bool
			if value, ok = holder[key]; !ok {
				return nil, false
			}
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(holder) {
				return nil, false
			}
			value = holder[i]
		default:
			return nil, false
		}
	}
	return value, true
}

// CheckTopOfBookSizes asserts the sizes of a mapped BTC or ETH ticker (issue
// #174): bid_qty and ask_qty are the venue's own raw fields times contractSize,
// the base asset one contract of the market holds, and CheckTopOfBookValue
// passes.
func CheckTopOfBookSizes(exchangeID string, raw ccxt.Ticker, mapped domain.Ticker, contractSize decimal.Decimal) error {
	fields, ok := topOfBookFields[exchangeID]
	if !ok {
		return fmt.Errorf("top of book %s: the sizes of %s have no verified source", mapped.Symbol, exchangeID)
	}
	if !contractSize.IsPositive() {
		return fmt.Errorf("top of book %s: contract size is %s", mapped.Symbol, contractSize)
	}
	info, ok := raw.Info.(map[string]any)
	if !ok {
		return fmt.Errorf("top of book %s: raw ticker has no info", mapped.Symbol)
	}
	if err := CheckTopOfBookValue(mapped); err != nil {
		return err
	}
	for i, side := range []struct {
		name string
		qty  decimal.NullDecimal
	}{{"bid_qty", mapped.BidQty}, {"ask_qty", mapped.AskQty}} {
		value, _ := RawField(info, fields[i])
		contracts, err := decimal.NewFromString(fmt.Sprint(value))
		if err != nil {
			return fmt.Errorf("top of book %s: raw info has no number in %q (got %v)", mapped.Symbol, fields[i], value)
		}
		if want := contracts.Mul(contractSize); !side.qty.Decimal.Equal(want) {
			return fmt.Errorf("top of book %s: %s is %s, the venue's %s contracts of %s are %s",
				mapped.Symbol, side.name, side.qty.Decimal, contracts, contractSize, want)
		}
	}
	return nil
}

// CheckTopOfBookValue asserts that a BTC or ETH ticker has a positive size at
// the best bid and at the best ask, each worth between MinTopOfBookUSD and
// MaxTopOfBookUSD at its price. It is for what an adapter emits, where the raw
// reply is gone.
func CheckTopOfBookValue(t domain.Ticker) error {
	for _, side := range []struct {
		name  string
		qty   decimal.NullDecimal
		price decimal.Decimal
	}{{"bid", t.BidQty, t.Bid}, {"ask", t.AskQty, t.Ask}} {
		if !side.qty.Valid || !side.qty.Decimal.IsPositive() {
			return fmt.Errorf("top of book %s: %s_qty is not a positive size (%v)", t.Symbol, side.name, side.qty)
		}
		value := side.qty.Decimal.Mul(side.price)
		if value.LessThan(MinTopOfBookUSD) || value.GreaterThan(MaxTopOfBookUSD) {
			return fmt.Errorf("top of book %s: %s_qty %s at %s is worth %s, want %s to %s (a size in contracts?)",
				t.Symbol, side.name, side.qty.Decimal, side.price, value, MinTopOfBookUSD, MaxTopOfBookUSD)
		}
	}
	return nil
}
