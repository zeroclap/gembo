package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/pkg/quotecadence"
)

var t0 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// quoteMsg is a message that brings a quote: the venue stamped it sourceAge
// before the adapter received it at t0+at.
func quoteMsg(symbol, bid, ask string, at, sourceAge time.Duration) domain.Ticker {
	received := t0.Add(at)
	return domain.Ticker{
		ExchangeID: "okx", Symbol: symbol,
		Bid: dec(bid), Ask: dec(ask),
		SourceTime: received.Add(-sourceAge), ReceivedAt: received, QuoteReceivedAt: received,
	}
}

func rowOf(t *testing.T, c *quotecadence.Tracker, symbol string, window time.Duration) symbolCadence {
	t.Helper()
	for _, r := range cadenceRows(c, window) {
		if r.symbol == symbol {
			return r
		}
	}
	t.Fatalf("no row for %s in %+v", symbol, cadenceRows(c, window))
	return symbolCadence{}
}

const btc = "BTC/USDT:USDT"

func TestGapsAreBetweenChangesNotBetweenMessages(t *testing.T) {
	c := quotecadence.New()
	for _, m := range []domain.Ticker{
		quoteMsg(btc, "100", "101", 0, 50*time.Millisecond),                         // joins: remembered, not a change
		quoteMsg(btc, "100", "101", 100*time.Millisecond, 50*time.Millisecond),      // same quote again
		quoteMsg(btc, "100", "101", 200*time.Millisecond, 50*time.Millisecond),      // and again
		quoteMsg(btc, "100.5", "101", 300*time.Millisecond, 50*time.Millisecond),    // change 1: no gap before it
		quoteMsg(btc, "100.5", "101", 400*time.Millisecond, 50*time.Millisecond),    // repeated
		quoteMsg(btc, "100.5", "101.5", 1000*time.Millisecond, 70*time.Millisecond), // change 2, 700 ms after 1
		quoteMsg(btc, "100.5", "101.6", 1100*time.Millisecond, 90*time.Millisecond), // change 3, 100 ms after 2
	} {
		c.Observe(m)
	}

	r := rowOf(t, c, btc, 2*time.Second)
	if r.messages != 7 || r.changes != 3 {
		t.Fatalf("messages = %d, changes = %d, want 7 and 3", r.messages, r.changes)
	}
	// The gaps are 700 ms and 100 ms. Between messages they would be 100 ms and 600 ms.
	if r.gaps != 2 || r.gap10 != 100*time.Millisecond || r.gap50 != 100*time.Millisecond || r.gap95 != 700*time.Millisecond {
		t.Fatalf("gaps = %d, p10 %s, p50 %s, p95 %s, want 2, 100ms, 100ms, 700ms", r.gaps, r.gap10, r.gap50, r.gap95)
	}
	if r.perSecond != 3.5 {
		t.Fatalf("msg/s = %v, want 7 messages over 2 s = 3.5", r.perSecond)
	}
}

func TestASymbolWithNoChangeHasMessagesAndNoGap(t *testing.T) {
	c := quotecadence.New()
	for i := range 6 {
		c.Observe(quoteMsg(btc, "100", "101", time.Duration(i)*time.Second, 10*time.Millisecond))
	}
	// One change is not a gap: nothing before it to measure from.
	c.Observe(quoteMsg("ETH/USDT:USDT", "10", "11", 0, 10*time.Millisecond))
	c.Observe(quoteMsg("ETH/USDT:USDT", "10.5", "11", time.Second, 10*time.Millisecond))

	still := rowOf(t, c, btc, 10*time.Second)
	if still.messages != 6 || still.changes != 0 || still.gaps != 0 {
		t.Fatalf("BTC = %+v, want 6 messages, no change, no gap", still)
	}
	once := rowOf(t, c, "ETH/USDT:USDT", 10*time.Second)
	if once.changes != 1 || once.gaps != 0 {
		t.Fatalf("ETH = %+v, want one change and no gap", once)
	}
	if got := fmtDuration(still.gap50, still.gaps); got != "-" {
		t.Fatalf("a symbol with no gap prints %q, want -", got)
	}
	rep := cadenceReport{all: cadenceRows(c, 10*time.Second)}
	if rep.quiet() != 1 {
		t.Fatalf("quiet symbols = %d, want 1 (BTC)", rep.quiet())
	}
}

func TestOnlyABidOrAnAskMovingIsAChange(t *testing.T) {
	c := quotecadence.New()
	c.Observe(quoteMsg(btc, "100", "101", 0, 0))

	sizes := quoteMsg(btc, "100", "101", 100*time.Millisecond, 0)
	sizes.BidQty = decimal.NewNullDecimal(dec("7")) // another size at the same price
	c.Observe(sizes)

	priceOnly := domain.Ticker{ExchangeID: "okx", Symbol: btc, Price: dec("100.4"), Volume24h: dec("5"), ReceivedAt: t0.Add(200 * time.Millisecond)}
	c.Observe(priceOnly) // no bid or ask: not a quote

	r := rowOf(t, c, btc, time.Second)
	if r.messages != 3 || r.changes != 0 {
		t.Fatalf("messages = %d, changes = %d, want 3 and 0", r.messages, r.changes)
	}
}

func TestAPriceUpdateBeforeTheFirstQuoteIsNotABaseline(t *testing.T) {
	c := quotecadence.New()
	c.Observe(domain.Ticker{ExchangeID: "gate", Symbol: btc, Price: dec("100"), ReceivedAt: t0})
	c.Observe(quoteMsg(btc, "100", "101", 100*time.Millisecond, 0)) // the first quote: remembered
	c.Observe(quoteMsg(btc, "100", "102", 200*time.Millisecond, 0)) // the first change

	r := rowOf(t, c, btc, time.Second)
	if r.messages != 3 || r.changes != 1 {
		t.Fatalf("messages = %d, changes = %d, want 3 and 1", r.messages, r.changes)
	}
}

func TestExchangeTimeToReceiptCountsOnlyAMessageThatBroughtItsQuote(t *testing.T) {
	c := quotecadence.New()
	c.Observe(quoteMsg(btc, "100", "101", 0, 40*time.Millisecond))
	c.Observe(quoteMsg(btc, "100", "102", time.Second, 120*time.Millisecond))
	// A price update on a venue with separate streams repeats a quote received
	// four seconds ago: it says nothing about how long a quote took.
	repeated := quoteMsg(btc, "100", "102", 2*time.Second, 4*time.Second)
	repeated.QuoteReceivedAt = t0.Add(time.Second)
	c.Observe(repeated)
	// A quote with no exchange time has no age.
	noSource := quoteMsg(btc, "100", "103", 3*time.Second, 0)
	noSource.SourceTime = time.Time{}
	c.Observe(noSource)

	r := rowOf(t, c, btc, 4*time.Second)
	if r.ages != 2 || r.age50 != 40*time.Millisecond || r.age95 != 120*time.Millisecond {
		t.Fatalf("ages = %d, p50 %s, p95 %s, want 2, 40ms, 120ms", r.ages, r.age50, r.age95)
	}
	if r.messages != 4 || r.changes != 2 {
		t.Fatalf("messages = %d, changes = %d, want 4 and 2", r.messages, r.changes)
	}
}

func TestAMessageWithNoReceiptTimeIsStampedWhenItIsRead(t *testing.T) {
	c := quotecadence.New()
	clock := t0
	c.Now = func() time.Time { clock = clock.Add(250 * time.Millisecond); return clock }
	for _, ask := range []string{"101", "102", "103"} {
		m := quoteMsg(btc, "100", ask, 0, 0)
		m.ReceivedAt, m.QuoteReceivedAt = time.Time{}, time.Time{}
		c.Observe(m)
	}
	r := rowOf(t, c, btc, time.Second)
	if r.changes != 2 || r.gaps != 1 || r.gap50 != 250*time.Millisecond {
		t.Fatalf("row = %+v, want 2 changes and one gap of 250ms", r)
	}
	if r.ages != 0 {
		t.Fatalf("ages = %d, want none: there is no receipt time to measure to", r.ages)
	}
}

func TestPickGivesTheNamedSymbolsInOrderAndOnlyTheListedOnes(t *testing.T) {
	rows := []symbolCadence{{symbol: "ETH/USDT:USDT", messages: 4}, {symbol: "SOL/USDT:USDT", messages: 9}}
	listed := map[string]struct{}{btc: {}, "ETH/USDT:USDT": {}, "SOL/USDT:USDT": {}}

	got := pick(rows, []string{btc, "ETH/USDT:USDT", "XRP/USDT:USDT"}, listed)

	// BTC is listed and silent: a row with no messages. XRP is not listed: none.
	if len(got) != 2 || got[0].symbol != btc || got[0].messages != 0 || got[1].symbol != "ETH/USDT:USDT" || got[1].messages != 4 {
		t.Fatalf("pick = %+v, want BTC with no messages, then ETH with 4", got)
	}
}

func TestTheLiquidContractsAreUSDTPerpetuals(t *testing.T) {
	for _, s := range liquidSymbols {
		if !strings.HasSuffix(s, "/USDT:USDT") {
			t.Errorf("%s is not a USDT perpetual: the default run reads those", s)
		}
	}
	if got := strings.Join(shortNames(liquidSymbols), ","); got != "BTC,ETH,SOL,XRP,DOGE" {
		t.Errorf("short names = %s", got)
	}
}

// scriptedVenue is a venue whose ticker stream says what a test scripted and
// then stays open, as a live one does.
type scriptedVenue struct {
	id       string
	markets  []domain.Market
	script   []domain.Ticker
	closeEnd bool // close the stream after the script

	marketsErr error
	gotSymbols []string
	ran        chan struct{}
}

func (v *scriptedVenue) ID() string { return v.id }

func (v *scriptedVenue) Run(ctx context.Context) error {
	<-ctx.Done()
	close(v.ran)
	return ctx.Err()
}

func (v *scriptedVenue) Markets(context.Context) ([]domain.Market, error) {
	return v.markets, v.marketsErr
}

func (v *scriptedVenue) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	v.gotSymbols = symbols
	ch := make(chan domain.Ticker, len(v.script)+1)
	for _, t := range v.script {
		ch <- t
	}
	if v.closeEnd {
		close(ch)
	}
	return ch, nil
}

func perp(symbol string) domain.Market {
	return domain.Market{ExchangeID: "okx", Symbol: symbol, QuoteAsset: "USDT", SettleAsset: "USDT", MarketType: domain.MarketTypePerpetual}
}

func spot(symbol string) domain.Market {
	return domain.Market{ExchangeID: "okx", Symbol: symbol, QuoteAsset: "USDT", MarketType: domain.MarketTypeSpot}
}

var usdtPerps = domain.MarketFilter{
	QuoteAssets: []string{"USDT"}, SettleAssets: []string{"USDT"}, MarketTypes: []domain.MarketType{domain.MarketTypePerpetual},
}

func newScripted() *scriptedVenue {
	return &scriptedVenue{
		id: "okx",
		markets: []domain.Market{
			perp(btc), perp("ETH/USDT:USDT"), perp("DOGE/USDT:USDT"), spot("BTC/USDT"),
		},
		ran: make(chan struct{}),
	}
}

func TestMeasureCadenceReadsEveryMarketTheFilterLetsThroughAndReportsTheLiquidOnes(t *testing.T) {
	v := newScripted()
	v.markets = append(v.markets, perp("ZZZ/USDT:USDT"))
	v.script = []domain.Ticker{
		quoteMsg("ZZZ/USDT:USDT", "99", "100", 0, 20*time.Millisecond), // flickers, and is not a liquid contract
		quoteMsg("ZZZ/USDT:USDT", "99", "101", 10*time.Millisecond, 20*time.Millisecond),
		quoteMsg("ZZZ/USDT:USDT", "99", "102", 20*time.Millisecond, 20*time.Millisecond),
		quoteMsg("ETH/USDT:USDT", "99", "100", 0, 20*time.Millisecond),
		quoteMsg("ETH/USDT:USDT", "99", "101", 50*time.Millisecond, 20*time.Millisecond),
		quoteMsg(btc, "99", "100", 0, 20*time.Millisecond),
		quoteMsg(btc, "99", "101", 100*time.Millisecond, 20*time.Millisecond),
		quoteMsg(btc, "99", "102", 400*time.Millisecond, 20*time.Millisecond),
	}
	o := cadenceOptions{venues: []string{"okx"}, duration: 100 * time.Millisecond, timeout: time.Second, filter: usdtPerps}

	rep := measureCadence(context.Background(), v, o)

	if rep.err != nil {
		t.Fatal(rep.err)
	}
	if want := []string{"BTC/USDT:USDT", "DOGE/USDT:USDT", "ETH/USDT:USDT", "ZZZ/USDT:USDT"}; strings.Join(v.gotSymbols, ",") != strings.Join(want, ",") {
		t.Fatalf("subscribed to %v, want %v: every perpetual, and not the spot market", v.gotSymbols, want)
	}
	if rep.subscribed != 4 || len(rep.all) != 3 || rep.total() != 8 {
		t.Fatalf("subscribed %d, saw %d symbols and %d messages, want 4, 3 and 8", rep.subscribed, len(rep.all), rep.total())
	}
	// The liquid contracts the venue lists, in the order of liquidSymbols: BTC,
	// ETH and DOGE, which is listed and said nothing. SOL and XRP are not listed.
	var got []string
	for _, r := range rep.shown {
		got = append(got, r.symbol)
	}
	if want := "BTC/USDT:USDT,ETH/USDT:USDT,DOGE/USDT:USDT"; strings.Join(got, ",") != want {
		t.Fatalf("shown = %v, want %s", got, want)
	}
	if rep.shown[0].changes != 2 || rep.shown[2].messages != 0 {
		t.Fatalf("shown = %+v, want BTC with 2 changes and DOGE with no messages", rep.shown)
	}
	if rep.window < o.duration || rep.window > 5*time.Second {
		t.Fatalf("window = %s, want about the duration %s", rep.window, o.duration)
	}
	select {
	case <-v.ran:
	case <-time.After(2 * time.Second):
		t.Fatal("the adapter's Run was not stopped when the measurement ended")
	}
}

func TestMeasureCadenceWithSymbolsReadsThoseAndReportsAllOfThemInOrder(t *testing.T) {
	v := newScripted()
	v.script = []domain.Ticker{quoteMsg("ETH/USDT:USDT", "99", "100", 0, 0), quoteMsg(btc, "99", "100", 0, 0)}
	o := cadenceOptions{
		venues: []string{"okx"}, symbols: []string{"ETH/USDT:USDT", btc},
		duration: 50 * time.Millisecond, timeout: time.Second, filter: usdtPerps,
	}

	rep := measureCadence(context.Background(), v, o)

	if rep.err != nil {
		t.Fatal(rep.err)
	}
	if strings.Join(v.gotSymbols, ",") != "ETH/USDT:USDT,"+btc {
		t.Fatalf("subscribed to %v, want the two asked for", v.gotSymbols)
	}
	if len(rep.shown) != 2 {
		t.Fatalf("shown = %+v, want both symbols asked for", rep.shown)
	}
}

func TestMeasureCadenceFailsForASymbolTheVenueDoesNotList(t *testing.T) {
	v := newScripted()
	o := cadenceOptions{venues: []string{"okx"}, symbols: []string{btc, "NOPE/USDT:USDT"}, duration: time.Second, timeout: time.Second, filter: usdtPerps}

	rep := measureCadence(context.Background(), v, o)

	if rep.err == nil || !strings.Contains(rep.err.Error(), "NOPE/USDT:USDT") {
		t.Fatalf("err = %v, want it to name the symbol the venue does not list", rep.err)
	}
	if v.gotSymbols != nil {
		t.Fatalf("subscribed to %v although a symbol was not listed", v.gotSymbols)
	}
}

func TestMeasureCadenceSaysWhyAVenueHasNothing(t *testing.T) {
	o := cadenceOptions{venues: []string{"okx"}, duration: time.Second, timeout: 50 * time.Millisecond, filter: usdtPerps}

	silent := newScripted() // connects and says nothing
	if rep := measureCadence(context.Background(), silent, o); rep.err == nil || !strings.Contains(rep.err.Error(), "no ticker") {
		t.Errorf("silent venue: err = %v, want it to say no ticker came", rep.err)
	}

	closed := newScripted()
	closed.closeEnd = true
	if rep := measureCadence(context.Background(), closed, o); rep.err == nil || !strings.Contains(rep.err.Error(), "closed") {
		t.Errorf("closed stream: err = %v, want it to say the stream closed", rep.err)
	}

	broken := newScripted()
	broken.marketsErr = errors.New("boom")
	if rep := measureCadence(context.Background(), broken, o); rep.err == nil || !strings.Contains(rep.err.Error(), "boom") {
		t.Errorf("markets error: err = %v, want the venue's", rep.err)
	}

	empty := newScripted()
	empty.markets = []domain.Market{spot("BTC/USDT")}
	if rep := measureCadence(context.Background(), empty, o); rep.err == nil {
		t.Error("a venue with no market the filter lets through measured nothing and said nothing")
	}
}

func TestMeasureCadenceEndsWithTheContextAndKeepsWhatItRead(t *testing.T) {
	v := newScripted()
	v.script = []domain.Ticker{quoteMsg(btc, "99", "100", 0, 0), quoteMsg(btc, "99", "101", time.Second, 0)}
	o := cadenceOptions{venues: []string{"okx"}, duration: time.Hour, timeout: time.Second, filter: usdtPerps}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(60 * time.Millisecond); cancel() }()

	rep := measureCadence(ctx, v, o)

	if rep.err != nil || rep.total() != 2 {
		t.Fatalf("report = %+v, want the two messages read before the interrupt", rep)
	}
}

func TestMeasureVenuesMeasuresTheOthersWhenOneIsNotRegistered(t *testing.T) {
	okx := newScripted()
	okx.script = []domain.Ticker{quoteMsg(btc, "99", "100", 0, 0)}
	o := cadenceOptions{venues: []string{"ghost", "okx"}, duration: 50 * time.Millisecond, timeout: time.Second, filter: usdtPerps}

	reports := measureVenues(context.Background(), o, func(venue string) (quoteSource, error) {
		if venue == "okx" {
			return okx, nil
		}
		return nil, errors.New("exchange \"ghost\" not found")
	})

	if len(reports) != 2 || reports[0].venue != "ghost" || reports[0].err == nil || reports[1].venue != "okx" || reports[1].err != nil {
		t.Fatalf("reports = %+v, want ghost failed and okx measured, in the order asked", reports)
	}
}

func TestEveryRegisteredVenueCanBeMeasured(t *testing.T) {
	cfg := &config.Config{Exchanges: []config.ExchangeCfg{
		// What the config holds for a venue is kept, and its keys are not passed on.
		{ID: "okx", Enabled: false, MarketsPollInterval: time.Minute, APIKey: "k", Secret: "s", Passphrase: "p"},
	}}
	venues := []string{"bybit", "okx", "binance", "gate", "htx", "aster"}

	own := registryFor(cfg, venues)
	reg := exchanges.BuildPublicRegistry(own, discard())

	for _, id := range venues {
		ex, err := reg.Get(id)
		if err != nil {
			t.Errorf("%s: %v", id, err)
			continue
		}
		var _ quoteSource = ex
	}
	if len(own.Exchanges) != len(venues) {
		t.Fatalf("registry config holds %d venues, want %d", len(own.Exchanges), len(venues))
	}
	for _, e := range own.Exchanges {
		if !e.Enabled || e.APIKey != "" || e.Secret != "" || e.Passphrase != "" {
			t.Errorf("%s = %+v: want it enabled, with no keys", e.ID, e)
		}
		if e.ID == "okx" && e.MarketsPollInterval != time.Minute {
			t.Errorf("okx lost its configured poll interval: %+v", e)
		}
	}
	if len(cfg.Exchanges) != 1 || cfg.Exchanges[0].Enabled || cfg.Exchanges[0].APIKey != "k" {
		t.Fatalf("registryFor changed the config it was given: %+v", cfg.Exchanges)
	}
}

func TestACadenceRunWithABadDurationIsRefused(t *testing.T) {
	var out bytes.Buffer
	err := runCadence(context.Background(), &out, cadenceOptions{venues: []string{"okx"}}, &config.Config{}, discard())
	if err == nil || !strings.Contains(err.Error(), "-duration") {
		t.Fatalf("err = %v, want it to refuse a zero duration", err)
	}
}

func TestTheReportIsMarkdownWithADashForWhatWasNotMeasured(t *testing.T) {
	c := quotecadence.New()
	for _, m := range []domain.Ticker{
		quoteMsg(btc, "100", "101", 0, 30*time.Millisecond),
		quoteMsg(btc, "100", "102", 200*time.Millisecond, 30*time.Millisecond),
		quoteMsg(btc, "100", "103", 1700*time.Millisecond, 30*time.Millisecond),
		quoteMsg(btc, "100", "104", 3700*time.Millisecond, 30*time.Millisecond), // gaps of 1.5 s and 2 s
	} {
		c.Observe(m)
	}
	never := quoteMsg("ETH/USDT:USDT", "10", "11", 0, 0) // joins and never moves
	never.SourceTime = time.Time{}
	c.Observe(never)
	rows := cadenceRows(c, 10*time.Second)
	reports := []cadenceReport{
		{venue: "okx", window: 10 * time.Second, subscribed: 3, all: rows, shown: rows},
		{venue: "ghost", err: errors.New("exchange \"ghost\" not found")},
	}
	var out bytes.Buffer

	writeCadenceReport(&out, cadenceOptions{duration: 10 * time.Second}, reports)

	for _, want := range []string{
		"### okx",
		"5 messages in 10.0 s from 2 of 3 symbols: **0.5 msg/s**; 1 of them never moved their quote.",
		"| BTC/USDT:USDT | 0.4 | 3 | 1.50 s | 1.50 s | 2.00 s | 30 ms | 30 ms |",
		"| ETH/USDT:USDT | 0.1 | 0 | - | - | - | - | - |",
		"### ghost\n\nNot measured: exchange \"ghost\" not found.",
		"the table is BTC, ETH, SOL, XRP, DOGE: the contracts with the deepest books everywhere",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestDurationsPrintInTheUnitThatReadsBest(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                       "0 ms",
		1500 * time.Microsecond: "2 ms",
		87 * time.Millisecond:   "87 ms",
		999 * time.Millisecond:  "999 ms",
		time.Second:             "1.00 s",
		-120 * time.Millisecond: "-120 ms", // the venue's clock is ahead of ours
		5 * time.Second:         "5.00 s",
	} {
		if got := fmtDuration(d, 1); got != want {
			t.Errorf("fmtDuration(%s) = %q, want %q", d, got, want)
		}
	}
}
