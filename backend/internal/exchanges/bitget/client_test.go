package bitget

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	contractsRoute = "GET api.bitget.com/api/v2/mix/market/contracts"
	fundingRoute   = "GET api.bitget.com/api/v2/mix/market/current-fund-rate"

	btc = "BTC/USDT:USDT"
	eth = "ETH/USDT:USDT"
)

// The replies of these tests are written from Bitget's documentation and CCXT's
// samples of them, not taken from the venue (issue #247).

// contract is a USDT perpetual as the contract list states one.
func contract(baseCoin string, change ...func(map[string]any)) map[string]any {
	row := map[string]any{
		"symbol": baseCoin + "USDT", "baseCoin": baseCoin, "quoteCoin": "USDT",
		"supportMarginCoins": []any{"USDT"}, "symbolType": "perpetual", "symbolStatus": "normal",
		"minTradeNum": "0.001", "sizeMultiplier": "0.001", "volumePlace": "3",
		"pricePlace": "1", "priceEndStep": "1", "minTradeUSDT": "5",
		"makerFeeRate": "0.0002", "takerFeeRate": "0.0006", "fundInterval": "8", "isRwa": "NO",
		"minLever": "1", "maxLever": "125", "launchTime": "",
	}
	for _, c := range change {
		c(row)
	}
	return row
}

func set(key string, value any) func(map[string]any) {
	return func(row map[string]any) { row[key] = value }
}

func without(key string) func(map[string]any) {
	return func(row map[string]any) { delete(row, key) }
}

func envelope(t testing.TB, data any) string {
	t.Helper()
	return privatetest.Encode(t, map[string]any{"code": "00000", "msg": "success", "data": data})
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeClient is a client whose REST calls all go to v.
func fakeClient(v *privatetest.Venue) *Client {
	c := New(discardLogger())
	v.Install(c.api)
	c.configure = func(api *ccxtpro.Bitget) { v.Install(api) }
	return c
}

func TestMarketsReadsTheUSDTPerpetuals(t *testing.T) {
	v := privatetest.New(t)
	v.Reply(contractsRoute, 200, envelope(t, []any{
		contract("BTC"),
		contract("DOGE", set("sizeMultiplier", "0.1"), set("volumePlace", "2"), set("minTradeNum", "1")),
		contract("XAU", set("isRwa", "YES")),
		contract("GONE", set("symbolStatus", "off")),
		contract("SOON", set("symbolStatus", "listed")),
		contract("NOFLAG", without("isRwa")),
		contract("DATED", set("symbolType", "delivery"), set("deliveryTime", "1798416000000")),
	}))
	c := fakeClient(v)

	markets, err := c.Markets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]domain.Market{}
	for _, m := range markets {
		got[m.NativeID] = m
	}
	if len(got) != 6 {
		t.Fatalf("listed %d markets %v, want the 6 perpetuals and not the dated contract", len(markets), got)
	}
	if query := v.Only(contractsRoute).Query.Get("productType"); query != "USDT-FUTURES" {
		t.Errorf("asked for productType %q, want USDT-FUTURES", query)
	}

	for id, want := range map[string]struct {
		status domain.TradingStatus
		class  domain.AssetClass
		step   string
	}{
		"BTCUSDT":    {domain.TradingStatusTrading, domain.AssetClassCrypto, "0.001"},
		"DOGEUSDT":   {domain.TradingStatusTrading, domain.AssetClassCrypto, "0.1"},
		"XAUUSDT":    {domain.TradingStatusTrading, domain.AssetClassTradFi, "0.001"},
		"GONEUSDT":   {domain.TradingStatusNotTrading, domain.AssetClassCrypto, "0.001"},
		"SOONUSDT":   {domain.TradingStatusNotTrading, domain.AssetClassCrypto, "0.001"},
		"NOFLAGUSDT": {domain.TradingStatusTrading, domain.AssetClassUnknown, "0.001"},
	} {
		m := got[id]
		if m.TradingStatus != want.status || m.AssetClass != want.class {
			t.Errorf("%s: status %q class %q, want %q and %q", id, m.TradingStatus, m.AssetClass, want.status, want.class)
		}
		if m.AmountStep.String() != want.step {
			t.Errorf("%s: amount step %s, want %s", id, m.AmountStep, want.step)
		}
		if m.MarketType != domain.MarketTypePerpetual || m.SettleAsset != "USDT" || !m.ContractSize.Equal(decimal.NewFromInt(1)) {
			t.Errorf("%s: %s settled in %q of contract size %s, want a USDT perpetual of 1", id, m.MarketType, m.SettleAsset, m.ContractSize)
		}
	}
	b := got["BTCUSDT"]
	if b.Symbol != btc || b.MinAmount.String() != "0.001" || b.MinCost.String() != "5" ||
		b.TakerFee.String() != "0.0006" || b.NativeStatus != "normal" {
		t.Errorf("BTC: %+v", b)
	}
}

// CCXT gives sizeMultiplier "0.1" the two decimals of volumePlace without
// rescaling it, which is why ccxtutil.MapMarket reads the step from
// sizeMultiplier. If a CCXT upgrade stops this, that may no longer be needed.
func TestCCXTGetsTheAmountStepWrong(t *testing.T) {
	v := privatetest.New(t)
	v.Reply(contractsRoute, 200, envelope(t, []any{
		contract("DOGE", set("sizeMultiplier", "0.1"), set("volumePlace", "2")),
	}))
	c := fakeClient(v)
	raw, err := fetchContracts(c.api)
	if err != nil {
		t.Fatal(err)
	}
	if step := *raw[0].Precision.Amount; step != 0.01 {
		t.Errorf("CCXT's amount step is %v, not the 0.01 it gave on 4.5.92: check whether amountStepOf is still needed", step)
	}
}

// A failed or empty read is an error, never an empty list that would clear the
// markets.
func TestMarketsFailureIsAnError(t *testing.T) {
	for name, reply := range map[string]struct {
		status int
		body   string
	}{
		"gateway": {502, `bad gateway`},
		"refused": {400, `{"code":"40017","msg":"Parameter verification failed","data":null}`},
		"empty":   {200, `{"code":"00000","msg":"success","data":[]}`},
		"no data": {200, `{"code":"00000","msg":"success"}`},
	} {
		t.Run(name, func(t *testing.T) {
			v := privatetest.New(t)
			v.Reply(contractsRoute, reply.status, reply.body)
			if markets, err := fakeClient(v).Markets(context.Background()); err == nil {
				t.Errorf("Markets = %v, nil; want an error", markets)
			}
		})
	}
}

// The rate, the next settlement and the interval come from the current funding
// rate call, each contract with its own interval.
func TestFundingRates(t *testing.T) {
	next := time.Now().Add(time.Hour).Truncate(time.Second).UTC()
	row := func(id, rate, hours string) map[string]any {
		return map[string]any{
			"symbol": id, "fundingRate": rate, "fundingRateInterval": hours,
			"nextUpdate": strconv.FormatInt(next.UnixMilli(), 10), "minFundingRate": "-0.003", "maxFundingRate": "0.003",
		}
	}
	v := privatetest.New(t)
	v.Reply(contractsRoute, 200, envelope(t, []any{contract("BTC"), contract("ETH"), contract("SOL")}))
	v.Reply(fundingRoute, 200, envelope(t, []any{
		row("BTCUSDT", "0.0001", "8"),
		row("ETHUSDT", "-0.000025", "4"),
		row("SOLUSDT", "0.00005", "1"),
		row("NEWUSDT", "0.0001", "8"), // listed since the markets were loaded
	}))
	c := fakeClient(v)
	if err := c.markets.Load(c.loadMarkets); err != nil {
		t.Fatal(err)
	}

	ch := make(chan domain.FundingRate, 10)
	c.pollFundingRates(context.Background(), ch)
	close(ch)

	got := map[string]domain.FundingRate{}
	for fr := range ch {
		got[fr.Symbol] = fr
	}
	if len(got) != 3 {
		t.Fatalf("funding rates of %v, want BTC, ETH and SOL", got)
	}
	for symbol, want := range map[string]struct {
		rate  string
		hours int
	}{btc: {"0.0001", 8}, eth: {"-0.000025", 4}, "SOL/USDT:USDT": {"0.00005", 1}} {
		fr := got[symbol]
		if fr.ExchangeID != "bitget" || fr.Rate.String() != want.rate || fr.IntervalHours != want.hours || !fr.NextFundingTime.Equal(next) {
			t.Errorf("%s: %+v, want rate %s every %d h, next %s", symbol, fr, want.rate, want.hours, next)
		}
	}
	if query := v.Only(fundingRoute).Query.Get("productType"); query != "USDT-FUTURES" {
		t.Errorf("asked for productType %q, want USDT-FUTURES", query)
	}
}

// An error event, such as a refused subscription, must fail the calls waiting on
// the connection, which wsfeed then replaces, and not the process.
func TestAnErrorEventFailsTheWaitingCalls(t *testing.T) {
	api := ccxtpro.NewBitget(nil)
	client := api.Client("wss://ws.bitget.com/v2/ws/public")
	waiting := client.NewFuture("ticker:" + btc)

	var message map[string]any
	if err := json.Unmarshal([]byte(`{"event":"error","code":30006,"msg":"request too many"}`), &message); err != nil {
		t.Fatal(err)
	}
	api.DerivedExchange.HandleMessage(client, message)

	select {
	case r := <-waiting.Await():
		var ccxtErr *ccxt.Error
		if !errors.As(r.Err, &ccxtErr) {
			t.Fatalf("waiting call got %v (%T), want a CCXT error", r.Err, r.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting call was not failed")
	}
}

func TestShardsHoldAtMostShardSize(t *testing.T) {
	var symbols []string
	for i := range 2*shardSize + 10 {
		symbols = append(symbols, "C"+strconv.Itoa(i)+"/USDT:USDT")
	}
	got := shards(symbols)
	var sizes []int
	var all []string
	for _, s := range got {
		sizes = append(sizes, len(s))
		all = append(all, s...)
	}
	if want := []int{shardSize, shardSize, 10}; !slices.Equal(sizes, want) {
		t.Errorf("shard sizes %v, want %v", sizes, want)
	}
	if !slices.Equal(all, symbols) {
		t.Error("shards do not hold every symbol once, in order")
	}
}

func TestBookOptionsAskForTheSmallestDepthBitgetServes(t *testing.T) {
	v := privatetest.New(t)
	const route = "GET api.bitget.com/api/v2/mix/market/merge-depth"
	v.Reply(contractsRoute, 200, envelope(t, []any{contract("BTC")}))
	var levels []any
	for i := range 60 {
		levels = append(levels, []any{strconv.Itoa(100 + i), "1.5"})
	}
	bids := slices.Clone(levels)
	slices.Reverse(bids)
	v.Reply(route, 200, envelope(t, map[string]any{
		"asks": levels, "bids": bids, "ts": "1798416000000", "scale": "0.1", "precision": "scale0", "isMaxPrecision": "NO",
	}))
	c := fakeClient(v)

	for limit, want := range map[int]string{1: "1", 2: "5", 5: "5", 6: "15", 16: "50", 50: "50", 51: "max", 1000: "max"} {
		v.Forget()
		book, err := c.FetchOrderBook(context.Background(), btc, limit)
		if err != nil {
			t.Fatalf("limit %d: %v", limit, err)
		}
		if got := v.Only(route).Query.Get("limit"); got != want {
			t.Errorf("limit %d: asked for %q, want %q", limit, got, want)
		}
		if len(book.Bids) != min(limit, 60) || len(book.Asks) != min(limit, 60) {
			t.Errorf("limit %d: %d bids and %d asks", limit, len(book.Bids), len(book.Asks))
		}
		if book.SourceTime.UnixMilli() != 1_798_416_000_000 {
			t.Errorf("limit %d: source time %s, want the venue's", limit, book.SourceTime)
		}
	}
}
