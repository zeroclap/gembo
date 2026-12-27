package htx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// The replies here are written from HTX's API documentation, the examples in
// CCXT 4.5.92 and what HTX sent on 2026-12-27 (issue #244).

const (
	btc  = "BTC/USDT:USDT"
	doge = "DOGE/USDT:USDT"
	nvda = "NVDA/USDT:USDT"

	marketsRoute = "GET api.hbdm.vn/linear-swap-api/v1/swap_contract_info"
	fundingRoute = "GET api.hbdm.vn/v5/market/funding_rate"
	tickersRoute = "GET api.hbdm.vn/linear-swap-ex/market/detail/batch_merged"
	depthRoute   = "GET api.hbdm.vn/linear-swap-ex/market/depth"
	elementRoute = "GET api.hbdm.vn/linear-swap-api/v1/swap_query_elements"
)

func contract(id, size, created string, extra map[string]any) map[string]any {
	info := map[string]any{
		"symbol": strings.Split(id, "-")[0], "contract_code": id, "pair": id,
		"contract_size": json.Number(size), "price_tick": json.Number("0.1"),
		"delivery_date": "", "delivery_time": "", "create_date": created,
		"contract_status": 1, "settlement_date": "1781251200000",
		"support_margin_mode": "all", "business_type": "swap", "contract_type": "swap",
		"trade_partition": "USDT", "settlement_period": 8, "min_order_volume": json.Number("1.000000000000000000"),
		"labels": []string{"common"},
	}
	for k, v := range extra {
		info[k] = v
	}
	return info
}

func contractList(t *testing.T, extra ...map[string]any) string {
	t.Helper()
	list := append([]map[string]any{
		contract("BTC-USDT", "0.001", "20201021", nil),
		contract("DOGE-USDT", "100", "20201130", map[string]any{"settlement_period": 4}),
		contract("NVDA-USDT", "0.01", "20260416", map[string]any{"settlement_period": 1, "labels": []string{"common", "stock", "tradfi"}}),
		contract("OLD-USDT", "1", "20210101", map[string]any{"contract_status": 3}),
		contract("BTC-USDT-261225", "0.001", "20260925", map[string]any{
			"delivery_date": "20261225", "business_type": "futures", "contract_type": "quarter", "pair": "BTC-USDT",
		}),
	}, extra...)
	return privatetest.Encode(t, map[string]any{"status": "ok", "data": list, "ts": 1781250000000})
}

// elements is the reply of swap_query_elements for the contracts of
// contractList: ordinary bounds, but for those named in fixed, whose funding
// rate is held at one value.
func elements(t *testing.T, fixed ...string) string {
	t.Helper()
	var rows []map[string]any
	for _, code := range []string{"BTC-USDT", "DOGE-USDT", "NVDA-USDT", "OLD-USDT", "OPENAI-USDT", "CMCSA-USDT"} {
		floor, ceiling := "-0.020000000000000000", "0.020000000000000000"
		if slices.Contains(fixed, code) {
			floor, ceiling = "0.000050000000000000", "0.000050000000000000"
		}
		rows = append(rows, map[string]any{"contract_code": code, "funding_rate_floor": floor, "funding_rate_cap": ceiling})
	}
	return privatetest.Encode(t, map[string]any{"status": "ok", "data": rows, "ts": 1781250000000})
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func fakeClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := privatetest.New(t)
	v.Reply(marketsRoute, 200, contractList(t))
	v.Reply(elementRoute, 200, elements(t))
	c := New(discardLogger())
	c.configure = func(api *ccxtpro.Htx) { v.Install(api) }
	v.Install(c.api)
	return c, v
}

func marketsBySymbol(t *testing.T, c *Client) map[string]domain.Market {
	t.Helper()
	markets, err := c.Markets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]domain.Market{}
	for _, m := range markets {
		out[m.Symbol] = m
	}
	return out
}

// Only the USDT-margined list is asked for: no other route is served, so a
// request for the spot or coin-margined one fails the test.
func TestMarketsReadsTheContractList(t *testing.T) {
	c, v := fakeClient(t)
	got := marketsBySymbol(t, c)
	if q := v.Only(marketsRoute).Query.Get("business_type"); q != "all" {
		t.Errorf("business_type = %q", q)
	}

	m := got[btc]
	if m.MarketType != domain.MarketTypePerpetual || m.NativeID != "BTC-USDT" || m.ContractSize.String() != "0.001" ||
		m.TradingStatus != domain.TradingStatusTrading || m.AssetClass != domain.AssetClassCrypto {
		t.Errorf("BTC = %+v", m)
	}
	if m.ListedAt.Format(time.DateOnly) != "2020-10-21" {
		t.Errorf("BTC listed at %s", m.ListedAt)
	}
	// A stock is listed beside the coins: its labels say so.
	if m := got[nvda]; m.AssetClass != domain.AssetClassTradFi || m.TradingStatus != domain.TradingStatusTrading {
		t.Errorf("NVDA = %q, %q, want tradfi and trading", m.AssetClass, m.TradingStatus)
	}
	if m := got["OLD/USDT:USDT"]; m.TradingStatus != domain.TradingStatusNotTrading || m.NativeStatus != "3" {
		t.Errorf("a suspended contract is %q (%q)", m.TradingStatus, m.NativeStatus)
	}
	dated := 0
	for _, m := range got {
		if m.MarketType != domain.MarketTypePerpetual {
			dated++
		}
	}
	if dated != 1 {
		t.Errorf("%d contracts are not perpetuals, want the dated one", dated)
	}
}

// HTX marks no pre-market contract. One whose funding rate it has fixed is
// taken as one, so that it pairs with nothing; a stock with no label has no
// class; and a contract the second call does not name has no known status.
func TestMarketsTellsAPreMarketContractByItsFundingRate(t *testing.T) {
	c, v := fakeClient(t)
	v.Reply(marketsRoute, 200, contractList(t,
		contract("OPENAI-USDT", "0.001", "20260508", map[string]any{"labels": []string{"tradfi", "stock"}}),
		contract("CMCSA-USDT", "0.1", "20261022", map[string]any{"labels": []string{}}),
		contract("LATE-USDT", "1", "20201021", nil),
	))
	v.Reply(elementRoute, 200, elements(t, "OPENAI-USDT"))
	got := marketsBySymbol(t, c)

	for symbol, want := range map[string]struct {
		status domain.TradingStatus
		class  domain.AssetClass
	}{
		btc:                {domain.TradingStatusTrading, domain.AssetClassCrypto},
		"OPENAI/USDT:USDT": {domain.TradingStatusPreMarket, domain.AssetClassTradFi},
		"CMCSA/USDT:USDT":  {domain.TradingStatusTrading, domain.AssetClassUnknown},
		"LATE/USDT:USDT":   {domain.TradingStatusUnknown, domain.AssetClassCrypto},
	} {
		if m := got[symbol]; m.TradingStatus != want.status || m.AssetClass != want.class {
			t.Errorf("%s: %q %q, want %q %q", symbol, m.TradingStatus, m.AssetClass, want.status, want.class)
		}
	}
}

// Without the funding bounds no contract can be told from a pre-market one, so
// the markets are not served at all, and the collector keeps what it had.
func TestMarketsFailsWhenTheBoundsCannotBeRead(t *testing.T) {
	for name, reply := range map[string]struct {
		status int
		body   string
	}{
		"an error in the reply":     {200, `{"status":"error","err_code":1030,"err_msg":"no","ts":1}`},
		"a code CCXT does not know": {200, `{"code":"4321","message":"something new","data":null}`},
		"no contract":               {200, `{"status":"ok","data":[],"ts":1}`},
		"a server error":            {500, `oops`},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := fakeClient(t)
			v.Reply(elementRoute, reply.status, reply.body)
			if got, err := c.Markets(context.Background()); err == nil {
				t.Errorf("got %d markets and no error", len(got))
			}
		})
	}
}

// The trap of issue #49: CCXT states the minimum order in coins and the step in
// contracts. Both are contracts here, whatever the contract holds.
func TestMinimumOrderIsOneContract(t *testing.T) {
	c, _ := fakeClient(t)
	got := marketsBySymbol(t, c)
	for symbol, size := range map[string]string{btc: "0.001", doge: "100"} {
		m := got[symbol]
		if m.ContractSize.String() != size || m.MinAmount.String() != "1" || m.AmountStep.String() != "1" {
			t.Errorf("%s: contract size %s, min amount %s, step %s; want %s, 1 and 1",
				symbol, m.ContractSize, m.MinAmount, m.AmountStep, size)
		}
	}

	raw, err := c.api.FetchMarkets()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range raw {
		if ccxtutil.DerefString(m.Symbol) == doge && *m.Limits.Amount.Min != 100 {
			t.Errorf("CCXT's minimum for DOGE is now %v, not the contract size: is ccxtutil.minAmount still needed?", *m.Limits.Amount.Min)
		}
	}
}

func fundingReply(rate, at, next string) string {
	nextField := "null"
	if next != "" {
		nextField = `"` + next + `"`
	}
	return fmt.Sprintf(`{"code":"200","message":"Success","data":[{"contract_code":"X","funding_rate":%q,"funding_time":%q,"next_funding_time":%s}],"ts":"1781250000000"}`,
		rate, at, nextField)
}

func pollFunding(t *testing.T, c *Client) map[string]domain.FundingRate {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ch := make(chan domain.FundingRate, 64)
	c.pollFundingRates(ctx, pacer.New(1000, time.Second), ch)
	close(ch)
	out := map[string]domain.FundingRate{}
	for fr := range ch {
		out[fr.Symbol] = fr
	}
	return out
}

// Every contract that trades is asked for by itself. The interval is the time
// between the two settlements in the reply, or the contract's own when the reply
// names one settlement only, and never a default.
func TestFundingRatesAreReadForEachContract(t *testing.T) {
	c, v := fakeClient(t)
	v.Reply(marketsRoute, 200, contractList(t, contract("NOPE-USDT", "1", "20210101", map[string]any{"settlement_period": nil})))
	v.Handle(fundingRoute, func(r privatetest.Request) (int, string) {
		body := map[string]string{
			"BTC-USDT":  fundingReply("0.000083024939363172", "1781251200000", "1781280000000"), // 8 h
			"DOGE-USDT": fundingReply("-0.0001", "1781251200000", ""),
			"NVDA-USDT": fundingReply("0.0002", "1781251200000", "1781258400000"), // 2 h, which CCXT does not name
			"NOPE-USDT": fundingReply("0.0003", "1781251200000", ""),
		}[r.Query.Get("contract_code")]
		return 200, strings.Replace(body, `"X"`, `"`+r.Query.Get("contract_code")+`"`, 1)
	})

	got := pollFunding(t, c)
	if len(got) != 4 {
		t.Fatalf("got %d rates, want 4 (no suspended or dated contract): %v", len(got), got)
	}
	for symbol, want := range map[string]struct {
		rate  string
		hours int
	}{
		btc:              {"0.000083024939363172", 8},
		doge:             {"-0.0001", 4},
		nvda:             {"0.0002", 2},
		"NOPE/USDT:USDT": {"0.0003", 0},
	} {
		fr := got[symbol]
		if !strings.HasPrefix(want.rate, fr.Rate.String()) || fr.Rate.IsZero() || fr.IntervalHours != want.hours {
			t.Errorf("%s: rate %s every %d h, want %s every %d h", symbol, fr.Rate, fr.IntervalHours, want.rate, want.hours)
		}
		if fr.NextFundingTime.UnixMilli() != 1781251200000 || fr.FetchedAt.IsZero() {
			t.Errorf("%s: next settlement %s, fetched at %s", symbol, fr.NextFundingTime, fr.FetchedAt)
		}
	}
}

// One contract's error, an empty reply or an error under HTTP 200 loses that
// contract alone, and none of them is a rate of zero.
func TestAFundingRateThatCannotBeReadIsLeftOut(t *testing.T) {
	for name, body := range map[string]string{
		"no rows":              `{"code":"200","message":"Success","data":[],"ts":"1781250000000"}`,
		"a code CCXT knows":    `{"code":"1067","message":"invalid","data":null}`,
		"a code CCXT does not": `{"code":"4321","message":"something new","data":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, v := fakeClient(t)
			v.Handle(fundingRoute, func(r privatetest.Request) (int, string) {
				if r.Query.Get("contract_code") == "BTC-USDT" {
					return 200, body
				}
				return 200, fundingReply("0.0001", "1781251200000", "1781280000000")
			})
			got := pollFunding(t, c)
			if _, ok := got[btc]; ok || len(got) != 2 {
				t.Errorf("got %v, want DOGE and NVDA only", got)
			}
		})
	}
}

func TestARefusalEndsTheFundingPoll(t *testing.T) {
	c, v := fakeClient(t)
	var many []map[string]any
	for i := range 100 {
		many = append(many, contract(fmt.Sprintf("C%d-USDT", i), "1", "20210101", nil))
	}
	v.Reply(marketsRoute, 200, contractList(t, many...))
	v.Reply(fundingRoute, 429, `{"message":"too many requests"}`)
	if got := pollFunding(t, c); len(got) != 0 {
		t.Errorf("got %v", got)
	}
	if n := len(v.Sent(fundingRoute)); n == 0 || n > 2*fundingLanes {
		t.Errorf("%d requests after a refusal, want about one a lane", n)
	}
}

// The trap of issue #43: a CCXT upgrade took the bulk call away and nothing
// noticed. If it comes back, one request can replace one for each contract.
func TestCCXTHasNoBulkFundingCall(t *testing.T) {
	c, _ := fakeClient(t)
	_, err := c.api.FetchFundingRates()
	var ccxtErr *ccxt.Error
	if !errors.As(err, &ccxtErr) || ccxtErr.Type != "NotSupported" {
		t.Errorf("FetchFundingRates = %v, want NotSupported: the adapter may no longer need a call for each contract", err)
	}
}

// The price list has a bid and an ask of its own, older than the stream's. A poll
// must change neither the quote nor its time.
func TestAPricePollKeepsTheStreamedQuote(t *testing.T) {
	c, v := fakeClient(t)
	v.Reply(tickersRoute, 200, `{"status":"ok","ts":1781250000999,"ticks":[{"id":1,"ts":1781250000999,
		"ask":[70000.5,900],"bid":[70000.1,800],"open":"69000","close":"70000.2","low":"68000","high":"71000",
		"amount":"1234.5","count":5,"vol":"1234500","trade_turnover":"86000000",
		"business_type":"swap","contract_code":"BTC-USDT"}]}`)
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	prices, books, out := make(chan ccxt.Tickers, 4), make(chan ccxt.Tickers, 4), make(chan domain.Ticker, 4)
	go c.mergeTickerStreams(ctx, prices, books, out)
	go c.pollPrices(ctx, []string{btc}, prices)

	// The first poll finds no book, so nothing is published for it.
	select {
	case tk := <-out:
		t.Fatalf("published %+v before a book", tk)
	case <-time.After(500 * time.Millisecond):
	}
	at := int64(1781250001000)
	symbol := btc
	books <- ccxt.Tickers{Tickers: map[string]ccxt.Ticker{btc: {
		Symbol: &symbol, Timestamp: &at, Bid: new(71000.0), BidVolume: new(38.0), Ask: new(71000.1), AskVolume: new(205.0),
	}}}
	first := <-out
	// HTX's amount counts both sides of each trade.
	if first.Price.String() != "70000.2" || first.Volume24h.String() != "617.25" || first.Change24h.Valid {
		t.Errorf("price %s, volume %s, change %v; want 70000.2, 617.25 and null", first.Price, first.Volume24h, first.Change24h)
	}
	if first.BidQty.Decimal.String() != "0.038" || first.AskQty.Decimal.String() != "0.205" {
		t.Errorf("sizes %v and %v, want 38 and 205 contracts of 0.001", first.BidQty, first.AskQty)
	}

	again, err := c.api.FetchTickers()
	if err != nil {
		t.Fatal(err)
	}
	prices <- again
	second := <-out
	if !second.Bid.Equal(first.Bid) || !second.Ask.Equal(first.Ask) || !second.SourceTime.Equal(first.SourceTime) ||
		second.BidQty.Decimal.String() != "0.038" || !second.QuoteReceivedAt.Equal(first.QuoteReceivedAt) {
		t.Errorf("a price poll changed the quote: %+v, was %+v", second, first)
	}
}

func TestShardsHoldAtMostShardSizeOfOneSettlement(t *testing.T) {
	var symbols []string
	for i := range 2*shardSize + 7 {
		symbols = append(symbols, fmt.Sprintf("C%d/USDT:USDT", i))
	}
	var sizes []int
	var all []string
	for _, s := range shards(symbols) {
		sizes = append(sizes, len(s))
		all = append(all, s...)
	}
	if want := []int{shardSize, shardSize, 7}; !slices.Equal(sizes, want) {
		t.Errorf("shard sizes %v, want %v", sizes, want)
	}
	if !slices.Equal(all, symbols) {
		t.Error("shards do not hold every symbol once, in order")
	}
}

// A subscribe whose turn has not come when its session is thrown away is not
// made: CCXT would leave a goroutine waiting for good on it.
func TestAThrownAwaySessionSubscribesNothing(t *testing.T) {
	c, _ := fakeClient(t)
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatal(err)
	}
	session := c.openSession(t.Context(), []string{btc, doge}, make(chan ccxt.Tickers, 1))
	session.Close()
	for _, stream := range session.Streams {
		if _, err := stream.Watch(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: err = %v, want context.Canceled", stream.Name, err)
		}
	}
}

func TestFetchOrderBookAsksForTheSmallestBook(t *testing.T) {
	c, v := fakeClient(t)
	v.Handle(depthRoute, func(r privatetest.Request) (int, string) {
		levels, ok := map[string]int{"step0": 150, "step6": 20}[r.Query.Get("type")]
		if !ok || r.Query.Get("contract_code") != "BTC-USDT" {
			return 200, `{"status":"error","err_code":1030,"err_msg":"invalid type","ts":1}`
		}
		now := time.Now().UnixMilli()
		var bids, asks [][2]float64
		for i := range levels {
			bids = append(bids, [2]float64{45000 - float64(i), 7})
			asks = append(asks, [2]float64{45001 + float64(i), 9})
		}
		return 200, privatetest.Encode(t, map[string]any{"status": "ok", "ts": now, "ch": "market.BTC-USDT." + r.Query.Get("type"),
			"tick": map[string]any{"bids": bids, "asks": asks, "ts": now, "id": 1, "mrid": 1, "version": 1}})
	})
	if err := c.WarmDepth(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		levels, want int
		kind         string
	}{{5, 5, "step6"}, {20, 20, "step6"}, {21, 21, "step0"}, {50, 50, "step0"}, {1000, 150, "step0"}} {
		v.Forget()
		book, err := c.FetchOrderBook(context.Background(), btc, tc.levels)
		if err != nil {
			t.Fatalf("%d levels: %v", tc.levels, err)
		}
		if got := v.Only(depthRoute).Query.Get("type"); got != tc.kind {
			t.Errorf("%d levels: asked for %s, want %s", tc.levels, got, tc.kind)
		}
		if len(book.Bids) != tc.want || len(book.Asks) != tc.want || book.SourceTime.IsZero() || book.Validate() != nil {
			t.Errorf("%d levels: %d bids, %d asks at %s (%v)", tc.levels, len(book.Bids), len(book.Asks), book.SourceTime, book.Validate())
		}
		if book.Bids[0].Amount.String() != "7" {
			t.Errorf("amount %s, want the venue's 7 contracts", book.Bids[0].Amount)
		}
	}
	if _, err := c.FetchOrderBook(context.Background(), "NOSUCH/USDT:USDT", 5); err == nil {
		t.Error("an unlisted contract: no error")
	}
}

// On the socket an error is about the subscription whose id it names, and then no
// other is touched, or about the connection.
func TestAnErrorMessageFailsWhatItNames(t *testing.T) {
	const refusedHash, otherHash = "market.DOGE-USDT.bbo", "market.BTC-USDT.bbo"
	for name, tc := range map[string]struct {
		message   map[string]any
		wantOther string // the error type the other call gets, "" for none
		want      string
	}{
		"a refused contract":     {map[string]any{"id": "7", "status": "error", "err-code": "bad-request", "err-msg": "invalid topic"}, "", "ExchangeError"},
		"an id nobody waits for": {map[string]any{"id": "99", "status": "error", "err-code": "bad-request"}, "NetworkError", "NetworkError"},
		"no id":                  {map[string]any{"status": "error", "err-msg": "too many"}, "NetworkError", "NetworkError"},
		"a code":                 {map[string]any{"op": "sub", "err-code": int64(4007), "err-msg": "no"}, "NetworkError", "NetworkError"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := fakeClient(t)
			api := c.newAPI()
			client := api.Client("wss://api.hbdm.vn/linear-swap-ws")
			refused, other := client.NewFuture(refusedHash), client.NewFuture(otherHash)
			client.Subscriptions.Store(refusedHash, map[string]any{"id": "7", "messageHash": refusedHash})
			client.Subscriptions.Store(otherHash, map[string]any{"id": "8", "messageHash": otherHash})

			api.DerivedExchange.HandleMessage(client, tc.message)

			got := func(f *ccxt.Future) string {
				select {
				case r := <-f.Await():
					var ccxtErr *ccxt.Error
					if !errors.As(r.Err, &ccxtErr) {
						return fmt.Sprintf("%T", r.Err)
					}
					return string(ccxtErr.Type)
				case <-time.After(200 * time.Millisecond):
					return ""
				}
			}
			if g := got(refused); g != tc.want {
				t.Errorf("the call on DOGE got %q, want %q", g, tc.want)
			}
			if g := got(other); g != tc.wantOther {
				t.Errorf("the call on BTC got %q, want %q", g, tc.wantOther)
			}
			if tc.wantOther == "" {
				if _, still := client.Subscriptions.Load(refusedHash); still {
					t.Error("the refused subscription is kept: a later call would not ask for it again")
				}
			}
		})
	}
}

// Without the guard the same message panics, which is why it is there. If a CCXT
// upgrade stops this, that half of the guard may no longer be needed.
func TestAnUnguardedErrorMessagePanics(t *testing.T) {
	api := ccxtpro.NewHtx(nil)
	client := api.Client("wss://api.hbdm.vn/linear-swap-ws")
	client.Subscriptions.Store("x", map[string]any{"id": "7", "messageHash": "x"})
	defer func() {
		if recover() == nil {
			t.Error("an unguarded error message did not panic: check whether replyGuard.HandleMessage is still needed")
		}
	}()
	api.DerivedExchange.HandleMessage(client, map[string]any{"id": "7", "status": "error", "err-code": "bad-request"})
}
