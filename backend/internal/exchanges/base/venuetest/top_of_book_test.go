package venuetest

import (
	"strings"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestCheckTopOfBookSizes(t *testing.T) {
	// OKX's own reply: 660.55 and 536.57 contracts of 0.01 BTC.
	raw := ccxt.Ticker{Info: map[string]any{"bidSz": "660.55", "askSz": "536.57"}}
	size := decimal.RequireFromString("0.01")
	ticker := func(bidQty, askQty string) domain.Ticker {
		t := domain.Ticker{
			Symbol: "BTC/USDT:USDT", Bid: decimal.RequireFromString("47800"), Ask: decimal.RequireFromString("47801"),
		}
		if bidQty != "" {
			t.BidQty = decimal.NewNullDecimal(decimal.RequireFromString(bidQty))
		}
		if askQty != "" {
			t.AskQty = decimal.NewNullDecimal(decimal.RequireFromString(askQty))
		}
		return t
	}

	if err := CheckTopOfBookSizes("okx", raw, ticker("6.6055", "5.3657"), size); err != nil {
		t.Errorf("converted sizes: %v", err)
	}
	for name, tc := range map[string]struct {
		mapped domain.Ticker
		want   string
	}{
		// 660.55 BTC at 47,800 is 31.6 million: under the value bound, and
		// still not what the venue stated.
		"contracts served as base units": {ticker("660.55", "536.57"), "the venue's 660.55 contracts"},
		"converted twice":                {ticker("0.066055", "0.053657"), "the venue's 660.55 contracts"},
		"no size":                        {ticker("", "5.3657"), "bid_qty is not a positive size"},
		"a zero size":                    {ticker("6.6055", "0"), "ask_qty is not a positive size"},
		"worth too much":                 {ticker("6605500", "5.3657"), "a size in contracts?"},
		"worth next to nothing":          {ticker("6.6055", "0.000001"), "want 1 to 50000000"},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckTopOfBookSizes("okx", raw, tc.mapped, size)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to say %q", err, tc.want)
			}
		})
	}

	if err := CheckTopOfBookSizes("nosuch", raw, ticker("6.6055", "5.3657"), size); err == nil {
		t.Error("a venue with no verified source passed")
	}
	if err := CheckTopOfBookSizes("okx", raw, ticker("6.6055", "5.3657"), decimal.Zero); err == nil {
		t.Error("an unknown contract size passed")
	}
}

func TestRawFieldWalksObjectsAndLists(t *testing.T) {
	raw := map[string]any{"data": map[string]any{"size": "3"}, "bid": []any{13064.0, 38.0}, "ask": false}
	for path, want := range map[string]any{"data.size": "3", "bid.1": 38.0} {
		if got, ok := RawField(raw, path); !ok || got != want {
			t.Errorf("%s = %v, %v, want %v", path, got, ok, want)
		}
	}
	for _, path := range []string{"nope", "data.nope", "bid.2", "bid.-1", "bid.x", "ask.1"} {
		if got, ok := RawField(raw, path); ok {
			t.Errorf("%s = %v, want nothing", path, got)
		}
	}
}
