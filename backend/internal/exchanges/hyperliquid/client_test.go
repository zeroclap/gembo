package hyperliquid

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// Markets lists the main dex's perpetuals under Gembo's names, priced in USDT
// and settled in USDC, each with the coin the venue's requests take and the
// class, state and limits the rules give it. It asks for nothing about spot or
// builder-deployed markets.
func TestMarketsListsTheMainDexPerpetuals(t *testing.T) {
	v := newInfoVenue(t)

	markets, err := v.client().Markets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]domain.Market{}
	for _, m := range markets {
		got[m.Symbol] = m
	}
	if len(got) != 4 {
		t.Fatalf("listed %v, want the 4 contracts", got)
	}
	for symbol, want := range map[string]struct {
		native, base, step string
		status             domain.TradingStatus
	}{
		btc:             {"BTC", "BTC", "0.00001", domain.TradingStatusTrading},
		eth:             {"ETH", "ETH", "0.0001", domain.TradingStatusTrading},
		pepe:            {"kPEPE", "1000PEPE", "1", domain.TradingStatusTrading},
		"OLD/USDT:USDT": {"OLD", "OLD", "0.1", domain.TradingStatusNotTrading},
	} {
		m, ok := got[symbol]
		if !ok {
			t.Errorf("%s is not listed", symbol)
			continue
		}
		if m.NativeID != want.native || m.BaseAsset != want.base || m.SettleAsset != "USDC" || m.QuoteAsset != "USDT" || m.MarketType != domain.MarketTypePerpetual {
			t.Errorf("%s: native %q base %q settle %q quote %q type %s", symbol, m.NativeID, m.BaseAsset, m.SettleAsset, m.QuoteAsset, m.MarketType)
		}
		if m.AssetClass != domain.AssetClassCrypto || m.TradingStatus != want.status {
			t.Errorf("%s: class %s status %s, want crypto %s", symbol, m.AssetClass, m.TradingStatus, want.status)
		}
		if !m.ContractSize.Equal(dec("1")) || !m.AmountStep.Equal(dec(want.step)) {
			t.Errorf("%s: contract size %s amount step %s, want 1 and %s", symbol, m.ContractSize, m.AmountStep, want.step)
		}
		if !m.MinCost.Equal(dec("10")) {
			t.Errorf("%s: min cost %s, want the venue's $10", symbol, m.MinCost)
		}
	}
	for _, body := range v.asked("") {
		if body["type"] != "metaAndAssetCtxs" || body["dex"] != nil {
			t.Errorf("asked %v, want only the main dex's list", body)
		}
	}
}

// Loading the markets, which every stream does, asks for the spot tokens and the
// main dex's perpetuals: never the builder-deployed dexes, whose list the venue
// is asked for with perpDexs.
func TestLoadingMarketsLeavesBuilderDexesOut(t *testing.T) {
	v := newInfoVenue(t)
	v.loaded()

	for _, body := range v.asked("") {
		if kind := body["type"]; (kind != "metaAndAssetCtxs" && kind != "spotMeta") || body["dex"] != nil {
			t.Errorf("asked %v", body)
		}
	}
}

// A failed read is an error, never an empty list that would clear the markets.
func TestMarketsFailureIsAnError(t *testing.T) {
	v := newInfoVenue(t)
	v.reply("metaAndAssetCtxs", 502, `bad gateway`)
	if markets, err := v.client().Markets(context.Background()); err == nil {
		t.Errorf("Markets = %v, nil; want an error", markets)
	}
}

// The price is the middle of the book, or the mark price where the venue states
// no middle; the venue states no bid or ask, its impact prices are not one, and a
// delisted contract has no price.
func TestFetchPrices(t *testing.T) {
	v := newInfoVenue(t)
	c := v.loaded()

	tickers, err := c.fetchPrices()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]ccxt.Ticker{}
	for _, tk := range tickers {
		got[*tk.Symbol] = tk
	}
	if len(got) != 3 {
		t.Fatalf("priced %d contracts, want BTC, ETH and kPEPE and not the delisted OLD: %v", len(got), got)
	}
	for symbol, want := range map[string]struct{ last, volume float64 }{
		btc:  {100000.5, 1234.5},
		eth:  {3000.1, 5000}, // the mark price
		pepe: {0.012, 5},
	} {
		tk := got[symbol]
		if tk.Last == nil || *tk.Last != want.last || tk.BaseVolume == nil || *tk.BaseVolume != want.volume {
			t.Errorf("%s: last %v volume %v, want %v and %v", symbol, tk.Last, tk.BaseVolume, want.last, want.volume)
		}
		if tk.Bid != nil || tk.Ask != nil || tk.Percentage != nil {
			t.Errorf("%s: bid %v ask %v change %v, want none", symbol, tk.Bid, tk.Ask, tk.Percentage)
		}
	}
}

// The two lists are matched by position, so a reply that does not hold them in
// step cannot be read: nothing is emitted and asking again is not tried.
func TestFetchPricesRefusesAReplyItCannotRead(t *testing.T) {
	for name, reply := range map[string]string{
		"one part":           `[{"universe":[]}]`,
		"lengths differ":     `[{"universe":[{"name":"BTC"}]},[]]`,
		"not a list":         `{"universe":[]}`,
		"universe not a map": `[[],[]]`,
	} {
		t.Run(name, func(t *testing.T) {
			v := newInfoVenue(t)
			c := v.loaded()
			v.reply("metaAndAssetCtxs", 200, reply)
			tickers, err := c.fetchPrices()
			if err == nil {
				t.Fatalf("read %v", tickers)
			}
			if retryable(err) {
				t.Errorf("%v: retryable, but it would read the same again", err)
			}
		})
	}
}

// A failed request is worth asking again; an unreadable reply is not.
func TestRetryable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&ccxt.Error{Type: "RateLimitExceeded"}, true},
		{fmt.Errorf("hyperliquid: %w", &ccxt.Error{Type: "ExchangeNotAvailable"}), true},
		{fmt.Errorf("hyperliquid: %w", &ccxt.Error{Type: "BadRequest"}), false},
		{fmt.Errorf("hyperliquid: %w: %w", errUnreadable, errors.New("x")), false},
		{errors.New("unknown"), true},
	} {
		if got := retryable(tc.err); got != tc.want {
			t.Errorf("retryable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// predicted is a predictedFundings reply: each coin's rate at several venues,
// of which only Hyperliquid's own entry is read. ETH states no interval, kPEPE
// no entry for Hyperliquid at all.
func predicted(btcNext int64) string {
	return fmt.Sprintf(`[
 ["BTC",[["BinPerp",{"fundingRate":"0.0001","nextFundingTime":1,"fundingIntervalHours":8}],
         ["HlPerp",{"fundingRate":"0.0000125","nextFundingTime":%d,"fundingIntervalHours":1}]]],
 ["ETH",[["HlPerp",{"fundingRate":"0","nextFundingTime":%d}]]],
 ["kPEPE",[["HlPerp",null],["BinPerp",{"fundingRate":"0","nextFundingTime":2,"fundingIntervalHours":4}]]]
]`, btcNext, btcNext)
}

func pollOnce(t *testing.T, c *Client) map[string]domain.FundingRate {
	t.Helper()
	ch := make(chan domain.FundingRate, 16)
	c.pollFundingRates(context.Background(), ch)
	close(ch)
	got := map[string]domain.FundingRate{}
	for fr := range ch {
		got[fr.Symbol] = fr
	}
	return got
}

// A rate carries the interval and the time of the next payment that the venue
// states, not CCXT's fixed hour; what the venue does not state is unknown. A
// delisted contract pays nothing.
func TestPollFundingRatesCarriesTheVenuesSchedule(t *testing.T) {
	v := newInfoVenue(t)
	c := v.loaded()
	next := time.Now().Add(30 * time.Minute).Truncate(time.Millisecond).UTC()
	v.reply("predictedFundings", 200, predicted(next.UnixMilli()))

	got := pollOnce(t, c)
	if len(got) != 3 {
		t.Fatalf("emitted %v, want BTC, ETH and kPEPE", got)
	}
	if fr := got[btc]; fr.IntervalHours != 1 || !fr.NextFundingTime.Equal(next) {
		t.Errorf("BTC: interval %d h next %s, want 1 h at %s", fr.IntervalHours, fr.NextFundingTime, next)
	}
	if fr := got[btc]; !fr.Rate.Equal(dec("0.0000125")) || !fr.MarkPrice.Equal(dec("100002")) || !fr.IndexPrice.Equal(dec("99999")) {
		t.Errorf("BTC: rate %s mark %s index %s", fr.Rate, fr.MarkPrice, fr.IndexPrice)
	}
	if fr := got[eth]; !fr.Rate.Equal(dec("-0.00002")) {
		t.Errorf("ETH: rate %s", fr.Rate)
	}
	for _, symbol := range []string{eth, pepe} {
		if fr := got[symbol]; fr.IntervalHours != 0 || !fr.NextFundingTime.IsZero() {
			t.Errorf("%s: interval %d h next %s, want unknown: the venue stated neither", symbol, fr.IntervalHours, fr.NextFundingTime)
		}
	}
}

// Failing to read the schedule is retried while the failure is transient, so that
// rates of known interval are not replaced by rates of unknown interval; a reply
// that cannot be read emits the rates with no interval and does not retry.
func TestPollFundingRatesScheduleFailures(t *testing.T) {
	next := time.Now().Add(30 * time.Minute).UnixMilli()

	t.Run("transient", func(t *testing.T) {
		v := newInfoVenue(t)
		c := v.loaded()
		var calls int
		v.handle("predictedFundings", func(map[string]any) (int, string) {
			if calls++; calls == 1 {
				return 502, `bad gateway`
			}
			return 200, predicted(next)
		})
		if got := pollOnce(t, c); got[btc].IntervalHours != 1 {
			t.Errorf("after a retry BTC has interval %d h, want 1: %v", got[btc].IntervalHours, got)
		}
		if calls != 2 {
			t.Errorf("%d requests, want a second", calls)
		}
	})

	for name, reply := range map[string]string{
		"not the documented shape": `{"BTC":{}}`,
		"a pair of one":            `[["BTC"]]`,
		"an entry of one":          `[["BTC",[["HlPerp"]]]]`,
	} {
		t.Run(name, func(t *testing.T) {
			v := newInfoVenue(t)
			c := v.loaded()
			var calls int
			v.handle("predictedFundings", func(map[string]any) (int, string) { calls++; return 200, reply })

			got := pollOnce(t, c)
			if len(got) != 3 || calls != 1 {
				t.Fatalf("emitted %d rates after %d requests, want 3 after 1", len(got), calls)
			}
			for symbol, fr := range got {
				if fr.IntervalHours != 0 || !fr.NextFundingTime.IsZero() {
					t.Errorf("%s: interval %d h next %s, want unknown", symbol, fr.IntervalHours, fr.NextFundingTime)
				}
			}
		})
	}
}

// What the venue states replaces CCXT's computed hour, and a stated time that has
// passed moves on by the venue's interval.
func TestWithSchedule(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000).UTC()
	const hour = int64(3_600_000)
	ccxtOwn := func() ccxt.FundingRate {
		stamp := float64(1)
		return ccxt.FundingRate{Interval: new("1h"), FundingTimestamp: &stamp, NextFundingTimestamp: &stamp}
	}
	for name, tc := range map[string]struct {
		schedule fundingSchedule
		interval int
		next     int64 // ms, 0 for none
	}{
		"nothing stated":      {fundingSchedule{}, 0, 0},
		"no interval":         {fundingSchedule{NextFundingTime: now.UnixMilli() + hour}, 0, 0},
		"interval only":       {fundingSchedule{IntervalHours: 4}, 4, 0},
		"ahead":               {fundingSchedule{NextFundingTime: now.UnixMilli() + hour/2, IntervalHours: 1}, 1, now.UnixMilli() + hour/2},
		"now is passed":       {fundingSchedule{NextFundingTime: now.UnixMilli(), IntervalHours: 1}, 1, now.UnixMilli() + hour},
		"two intervals late":  {fundingSchedule{NextFundingTime: now.UnixMilli() - 9*hour, IntervalHours: 4}, 4, now.UnixMilli() + 3*hour},
		"a negative interval": {fundingSchedule{NextFundingTime: now.UnixMilli() + hour, IntervalHours: -1}, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			got := mapFundingRate(withSchedule(ccxtOwn(), tc.schedule, now), now)
			if got.IntervalHours != tc.interval {
				t.Errorf("interval %d, want %d", got.IntervalHours, tc.interval)
			}
			if tc.next == 0 {
				if !got.NextFundingTime.IsZero() {
					t.Errorf("next %s, want none", got.NextFundingTime)
				}
			} else if want := time.UnixMilli(tc.next).UTC(); !got.NextFundingTime.Equal(want) {
				t.Errorf("next %s, want %s", got.NextFundingTime, want)
			}
		})
	}
}

func price(symbol string, last, volume float64) ccxt.Ticker {
	return ccxt.Ticker{Symbol: &symbol, Last: &last, BaseVolume: &volume}
}

func book(symbol string, bid, ask float64, at int64) bookUpdate {
	ts := at
	return bookUpdate{
		book: ccxt.Ticker{Symbol: &symbol, Bid: &bid, Ask: &ask, BidVolume: new(2.5), AskVolume: new(3.5), Timestamp: &ts},
		at:   time.UnixMilli(at + 5).UTC(),
	}
}

// Nothing is published for a contract before its book, a price adds to the book
// held without moving the quote's time, and a contract that was not asked for is
// not published.
func TestMergeWaitsForABook(t *testing.T) {
	c := newInfoVenue(t).loaded()
	priceCh := make(chan []ccxt.Ticker)
	bookCh := make(chan []bookUpdate)
	out := make(chan domain.Ticker, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.mergeTickerStreams(context.Background(), []string{btc}, priceCh, bookCh, out)
	}()

	const at = int64(1_800_000_000_000)
	priceCh <- []ccxt.Ticker{price(btc, 100000, 10), price(eth, 3000, 20)}
	bookCh <- []bookUpdate{book(btc, 99999, 100001, at), book(eth, 2999, 3001, at)}
	priceCh <- []ccxt.Ticker{price(btc, 100002, 11)}
	close(priceCh)
	close(bookCh)
	<-done
	close(out)

	var got []domain.Ticker
	for tk := range out {
		got = append(got, tk)
	}
	if len(got) != 2 {
		t.Fatalf("published %d tickers, want BTC on its book and again on the next price: %+v", len(got), got)
	}
	first, second := got[0], got[1]
	if !first.Bid.Equal(dec("99999")) || !first.Ask.Equal(dec("100001")) || !first.Price.Equal(dec("100000")) {
		t.Errorf("first: bid %s ask %s price %s", first.Bid, first.Ask, first.Price)
	}
	if !first.BidQty.Decimal.Equal(dec("2.5")) || !first.AskQty.Decimal.Equal(dec("3.5")) {
		t.Errorf("first: sizes %v %v, want the venue's, which are in base units", first.BidQty, first.AskQty)
	}
	if !second.Price.Equal(dec("100002")) || !second.Bid.Equal(dec("99999")) {
		t.Errorf("second: last %s bid %s", second.Price, second.Bid)
	}
	if !second.SourceTime.Equal(first.SourceTime) || !second.SourceTime.Equal(time.UnixMilli(at).UTC()) {
		t.Errorf("quote time %s then %s, want the book's both times", first.SourceTime, second.SourceTime)
	}
	if first.Change24h.Valid {
		t.Errorf("change_24h %v, want none: it is not verified", first.Change24h)
	}
}

// bbo is a frame of the stream as documented.
func bbo(coin string, at int64, bid, ask string) string {
	return fmt.Sprintf(`{"channel":"bbo","data":{"coin":%q,"time":%d,"bbo":[{"px":%q,"sz":"2.5","n":1},{"px":%q,"sz":"3.5","n":2}]}}`, coin, at, bid, ask)
}

// next reads a ticker, or fails after a while.
func next(t *testing.T, ch <-chan domain.Ticker, what string) domain.Ticker {
	t.Helper()
	select {
	case tk, ok := <-ch:
		if !ok {
			t.Fatalf("stream closed waiting for %s", what)
		}
		return tk
	case <-time.After(10 * time.Second):
		t.Fatalf("after 10 s no %s", what)
	}
	return domain.Ticker{}
}

// The stream subscribes to the books of listed contracts only, publishes quotes
// merged with the price list, and replaces a dropped connection with a new one.
func TestTickersMergesTheStreamsAndRecoversFromADroppedConnection(t *testing.T) {
	v := newInfoVenue(t)
	stream := newFakeStream(t)
	c := v.client()
	quick(c)
	c.bookURL = stream.url()
	c.tickersPollInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Tickers(ctx, []string{btc, eth, "OLD/USDT:USDT", "NOSUCH/USDT:USDT"})
	if err != nil {
		t.Fatal(err)
	}

	for dialNo := range 2 {
		var d *fakeDial
		eventually(t, "a connection that subscribed", func() bool {
			d = stream.dial(dialNo)
			return d != nil && len(d.subscribed()) == 2
		})
		if got := d.subscribed(); !slices.Equal(got, []string{"BTC", "ETH"}) {
			t.Fatalf("connection %d subscribed %v, want the listed contracts", dialNo, got)
		}
		at := time.Now().UnixMilli()
		bid := fmt.Sprintf("%d", 99999-dialNo)
		if err := d.send(bbo("BTC", at, bid, "100001")); err != nil {
			t.Fatal(err)
		}
		for {
			tk := next(t, ch, "BTC quoted by the new connection")
			if tk.Symbol == btc && tk.Bid.Equal(dec(bid)) && tk.Price.IsPositive() {
				if tk.ExchangeID != exchangeID || !tk.Volume24h.Equal(dec("1234.5")) || tk.SourceTime.UnixMilli() != at {
					t.Errorf("ticker %+v", tk)
				}
				break
			}
		}
		d.drop()
	}

	cancel()
	for range ch { // closed once the sources have ended
	}
}

// The venue closes a connection that asks for a coin it does not know. Once a
// markets read no longer lists the coin, the next connection leaves it out and
// the other contracts' books come.
func TestTickersLeavesOutACoinTheVenueNoLongerLists(t *testing.T) {
	v := newInfoVenue(t)
	stream := newFakeStream(t)
	c := v.client()
	quick(c)
	c.bookURL = stream.url()
	c.tickersPollInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Tickers(ctx, []string{btc, eth})
	if err != nil {
		t.Fatal(err)
	}
	var first *fakeDial
	eventually(t, "a connection that subscribed", func() bool {
		first = stream.dial(0)
		return first != nil && len(first.subscribed()) == 2
	})

	// ETH leaves the venue's list: asking for it now ends the connection.
	stream.forget("ETH")
	v.reply("metaAndAssetCtxs", 200, `[{"universe":[{"name":"BTC","szDecimals":5,"maxLeverage":50}],"collateralToken":0},
		[{"funding":"0.0000125","midPx":"100000.5","markPx":"100002","dayBaseVlm":"1234.5"}]]`)
	if _, err := c.Markets(ctx); err != nil {
		t.Fatal(err)
	}
	first.drop()

	var second *fakeDial
	eventually(t, "a connection without ETH", func() bool {
		for n := 1; stream.dial(n) != nil; n++ {
			if got := stream.dial(n).subscribed(); slices.Equal(got, []string{"BTC"}) {
				second = stream.dial(n)
				return true
			}
		}
		return false
	})
	at := time.Now().UnixMilli()
	if err := second.send(bbo("BTC", at, "99999", "100001")); err != nil {
		t.Fatal(err)
	}
	for {
		if tk := next(t, ch, "BTC quoted"); tk.Symbol == btc && tk.SourceTime.UnixMilli() == at {
			break
		}
	}

	cancel()
	for range ch { // closed once the sources have ended
	}
}

func TestTickersNeedsSymbols(t *testing.T) {
	if _, err := newInfoVenue(t).client().Tickers(context.Background(), nil); err == nil {
		t.Error("no symbols: no error")
	}
}
