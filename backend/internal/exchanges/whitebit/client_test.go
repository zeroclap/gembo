package whitebit

import (
	"context"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	btc = "BTC/USDT:USDT"
	eth = "ETH/USDT:USDT"
)

const (
	marketsRoute = "GET whitebit.com/api/v4/public/markets"
	assetsRoute  = "GET whitebit.com/api/v4/public/assets"
	tickerRoute  = "GET whitebit.com/api/v4/public/ticker"
	futuresRoute = "GET whitebit.com/api/v4/public/futures"
)

// listed is a row of WhiteBIT's market list (the fields CCXT and the rules read,
// as seen on 2026-12-29). change says what differs from an ordinary BTC contract.
func listed(market string, change map[string]any) map[string]any {
	row := map[string]any{
		"name": market, "stock": strings.TrimSuffix(strings.TrimSuffix(market, "_PERP"), "_USDT"), "money": "USDT",
		"stockPrec": "3", "moneyPrec": "1", "feePrec": "6", "makerFee": "0.01", "takerFee": "0.055",
		"minAmount": "0.001", "minTotal": "5", "maxTotal": "1000000000", "tradesEnabled": true,
		"isCollateral": false, "type": "futures", "isTradFiFutures": false, "delistedAt": nil,
		"stepSize": "0.001", "tickSize": "0.1",
	}
	for k, v := range change {
		row[k] = v
	}
	return row
}

// spot is a spot market of the same list, which CCXT reads in the same call.
func spot(market string) map[string]any {
	return listed(market, map[string]any{"type": "spot", "isTradFiFutures": false, "stockPrec": "6", "stepSize": "0.000001"})
}

// venue is a fake WhiteBIT that lists the given markets.
func venue(t *testing.T, markets ...map[string]any) *privatetest.Venue {
	t.Helper()
	v := privatetest.New(t)
	v.Reply(marketsRoute, 200, privatetest.Encode(t, markets))
	v.Reply(assetsRoute, 200, `{}`)
	return v
}

// client is a client of v.
func client(t *testing.T, v *privatetest.Venue) *Client {
	t.Helper()
	c := New(discardLogger())
	v.Install(c.api)
	return c
}

// Markets lists the perpetuals and no spot market, with the class and state the
// rules give them.
func TestMarketsListsPerpetualsOnly(t *testing.T) {
	c := client(t, venue(t,
		listed("BTC_PERP", nil),
		listed("AAPL_PERP", map[string]any{"type": "tradfiFutures", "isTradFiFutures": true}),
		listed("ODD_PERP", map[string]any{"type": "tradfiFutures", "isTradFiFutures": false}),
		listed("GONE_PERP", map[string]any{"delistedAt": "2026-12-31T00:00:00Z"}),
		listed("HALT_PERP", map[string]any{"tradesEnabled": false}),
		spot("BTC_USDT"),
	))

	markets, err := c.Markets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]domain.Market{}
	for _, m := range markets {
		if m.MarketType != domain.MarketTypePerpetual {
			t.Errorf("%s is a %s market, want perpetuals only", m.Symbol, m.MarketType)
		}
		got[m.Symbol] = m
	}
	if len(got) != 5 {
		t.Fatalf("got %d markets %v, want the 5 perpetuals", len(got), got)
	}

	for symbol, want := range map[string]struct {
		class  domain.AssetClass
		status domain.TradingStatus
	}{
		btc:              {domain.AssetClassCrypto, domain.TradingStatusTrading},
		"AAPL/USDT:USDT": {domain.AssetClassTradFi, domain.TradingStatusTrading},
		"ODD/USDT:USDT":  {domain.AssetClassUnknown, domain.TradingStatusTrading},
		"GONE/USDT:USDT": {domain.AssetClassCrypto, domain.TradingStatusNotTrading},
		"HALT/USDT:USDT": {domain.AssetClassCrypto, domain.TradingStatusNotTrading},
	} {
		m, ok := got[symbol]
		if !ok {
			t.Errorf("%s is not listed", symbol)
			continue
		}
		if m.AssetClass != want.class || m.TradingStatus != want.status {
			t.Errorf("%s: class %q status %q, want %q %q", symbol, m.AssetClass, m.TradingStatus, want.class, want.status)
		}
	}

	m := got[btc]
	if m.NativeID != "BTC_PERP" || m.SettleAsset != "USDT" || m.QuoteAsset != "USDT" || !m.ContractSize.Equal(decimal.NewFromInt(1)) {
		t.Errorf("BTC = %+v", m)
	}
	for name, got := range map[string]struct{ got, want string }{
		"amount step": {m.AmountStep.String(), "0.001"},
		"min amount":  {m.MinAmount.String(), "0.001"},
		"min cost":    {m.MinCost.String(), "5"},
		"taker fee":   {m.TakerFee.String(), "0.00055"},
		"maker fee":   {m.MakerFee.String(), "0.0001"},
	} {
		if got.got != got.want {
			t.Errorf("BTC %s = %s, want %s", name, got.got, got.want)
		}
	}
}

// futuresRow is a row of the futures list as WhiteBIT sends one.
func futuresRow(market, interval, rate string) map[string]any {
	row := map[string]any{
		"ticker_id": market, "stock_currency": strings.TrimSuffix(market, "_PERP"), "money_currency": "USDT",
		"last_price": "48000", "bid": "47999", "ask": "48001", "index_price": "48001.5", "mark_price": "48002.5",
		"funding_rate": rate, "next_funding_rate_timestamp": "1796716800000",
	}
	if interval != "" {
		var n any = interval
		if interval == "240" {
			n = 240
		}
		row["funding_interval_minutes"] = n
	}
	return row
}

// The interval, mark and index prices are read from the venue's row, which CCXT
// does not read. An interval that is missing or no whole number of hours stays
// unknown.
func TestFundingRatesReadWhatCCXTDoesNot(t *testing.T) {
	v := venue(t, listed("BTC_PERP", nil), listed("ETH_PERP", nil), listed("SOL_PERP", nil), listed("XRP_PERP", nil))
	v.Reply(futuresRoute, 200, privatetest.Encode(t, map[string]any{"success": true, "result": []any{
		futuresRow("BTC_PERP", "240", "0.0001"),
		futuresRow("ETH_PERP", "60", "-0.00002"),
		futuresRow("SOL_PERP", "90", "0.0001"),
		futuresRow("XRP_PERP", "", "0.0001"),
		futuresRow("NOSUCH_PERP", "60", "0.0001"),
	}}))
	c := client(t, v)

	ch := make(chan domain.FundingRate, 16)
	c.pollFundingRates(context.Background(), ch)
	close(ch)
	got := map[string]domain.FundingRate{}
	for r := range ch {
		got[r.Symbol] = r
	}
	if len(got) != 4 {
		t.Fatalf("got %d rates %v, want one for each listed market", len(got), got)
	}
	for symbol, hours := range map[string]int{btc: 4, eth: 1, "SOL/USDT:USDT": 0, "XRP/USDT:USDT": 0} {
		if got[symbol].IntervalHours != hours {
			t.Errorf("%s: interval %d h, want %d", symbol, got[symbol].IntervalHours, hours)
		}
	}
	r := got[btc]
	if r.Rate.String() != "0.0001" || r.MarkPrice.String() != "48002.5" || r.IndexPrice.String() != "48001.5" ||
		!r.NextFundingTime.Equal(time.Unix(1_796_716_800, 0)) || r.ExchangeID != exchangeID {
		t.Errorf("BTC rate = %+v", r)
	}
}

// The price list is read from the v4 ticker of every market, which carries the
// 24 h change: the swap type would read the futures list, which does not.
func TestPricesComeFromTheTickerOfEveryMarket(t *testing.T) {
	v := venue(t, listed("BTC_PERP", nil), spot("BTC_USDT"))
	v.Reply(tickerRoute, 200, `{"BTC_PERP":{"base_id":0,"quote_id":825,"last_price":"48281.8","quote_volume":"502192683.5","base_volume":"10300.4","isFrozen":false,"change":"-0.63"},`+
		`"BTC_USDT":{"base_id":1,"quote_id":825,"last_price":"48000","quote_volume":"1","base_volume":"1","isFrozen":false,"change":"0"}}`)
	c := client(t, v)
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatal(err)
	}

	tickers, err := c.fetchTickersRecovered()
	if err != nil {
		t.Fatal(err)
	}
	got := mapTicker(tickers.Tickers[btc], time.Now().UTC())
	if got.Price.String() != "48281.8" || got.Volume24h.String() != "10300.4" || !got.Change24h.Valid || got.Change24h.Decimal.String() != "-0.63" {
		t.Errorf("BTC = %+v", got)
	}
	if !got.Bid.IsZero() || !got.Ask.IsZero() || !got.SourceTime.IsZero() {
		t.Errorf("the price list carries a quote: %+v", got)
	}
}

// A contract is not published until its book has arrived, then carries the
// price list's values and the book's.
func TestTickersWaitForTheBook(t *testing.T) {
	f := newFakeStream(t)
	v := venue(t, listed("BTC_PERP", nil))
	v.Reply(tickerRoute, 200, `{"BTC_PERP":{"base_id":0,"quote_id":825,"last_price":"48281.8","quote_volume":"1","base_volume":"10","isFrozen":false,"change":"-0.63"}}`)
	c := client(t, v)
	c.bookURL = f.url()
	c.tickersPollInterval = 10 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ch, err := c.Tickers(ctx, []string{btc})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the subscription and a few price polls", func() bool {
		return f.dial(0) != nil && len(f.dial(0).sent()) > 0 && len(v.Sent(tickerRoute)) > 3
	})
	select {
	case tk := <-ch:
		t.Fatalf("published before a book: %+v", tk)
	default:
	}

	if err := f.dial(0).send(update("BTC_PERP", float64(time.Now().Unix()), 1, "48000.0", "48001.0")); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case tk := <-ch:
			if tk.Price.IsZero() {
				continue
			}
			if tk.Symbol != btc || tk.Bid.String() != "48000" || tk.Ask.String() != "48001" ||
				!tk.BidQty.Valid || tk.BidQty.Decimal.String() != "2.5" || tk.AskQty.Decimal.String() != "3.5" ||
				tk.Price.String() != "48281.8" || tk.SourceTime.IsZero() {
				t.Errorf("ticker = %+v", tk)
			}
			return
		case <-ctx.Done():
			t.Fatal("no ticker with a price and a book")
		}
	}
}

func TestMappingsReadTheStatedValues(t *testing.T) {
	if got := hours(decimal.NewFromInt(480)); got == nil || *got != "8h" {
		t.Errorf("480 minutes = %v", got)
	}
	if got := hours(decimal.NewFromInt(90)); got != nil {
		t.Errorf("90 minutes = %v, want unknown", *got)
	}
	if got := mapFundingRate(ccxt.FundingRate{}, time.Now()); got.IntervalHours != 0 {
		t.Errorf("a row with no info has interval %d", got.IntervalHours)
	}
}
