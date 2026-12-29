package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

const symbol = "DOGE/USDT:USDT"

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

type fakePublic struct{ market domain.Market }

func (f fakePublic) Markets(context.Context) ([]domain.Market, error) {
	return []domain.Market{f.market}, nil
}

func (f fakePublic) FetchOrderBook(context.Context, string, int) (base.OrderBook, error) {
	return base.OrderBook{
		Bids: []base.BookLevel{{Price: d("0.0999"), Amount: d("1")}},
		Asks: []base.BookLevel{{Price: d("0.1001"), Amount: d("1")}},
	}, nil
}

func doge() domain.Market {
	return domain.Market{
		Symbol: symbol, MarketType: domain.MarketTypePerpetual,
		ContractSize: d("1"), AmountStep: d("1"), MinAmount: d("1"), MinCost: d("5"),
	}
}

// fakeVenue is one account at one venue. It embeds the interface so that the
// guard can be put around it; what is not written here panics if called.
type fakeVenue struct {
	base.PrivateExchange
	id string

	free      string
	leftover  bool
	liqAway   string // how far the liquidation price is from the entry
	takeAfter int    // position reads after which the venue takes it; 0 never
	unmarked  bool   // the venue's close carries no mark
	closeFail bool

	pos    *base.ExchangePosition
	reads  int
	calls  []string
	trades []base.Trade
}

func (f *fakeVenue) ID() string { return f.id }

func (f *fakeVenue) FetchBalance(context.Context) ([]base.Balance, error) {
	return []base.Balance{{Currency: "USDT", Free: d(cmpOr(f.free, "10"))}}, nil
}

func (f *fakeVenue) FetchPositions(context.Context) ([]base.ExchangePosition, error) {
	if f.leftover {
		return []base.ExchangePosition{{Symbol: "BTC/USDT:USDT"}}, nil
	}
	return nil, nil
}

func (f *fakeVenue) SetMarginMode(_ context.Context, _ string, mode string, leverage int) error {
	f.calls = append(f.calls, "margin "+mode+" "+decimal.NewFromInt(int64(leverage)).String())
	return nil
}

func (f *fakeVenue) CreateMarketOrder(_ context.Context, _ string, side domain.OrderSide, amount float64, _ string) (*domain.ExchangeOrder, error) {
	f.calls = append(f.calls, "open "+string(side))
	f.hold(side, decimal.NewFromFloat(amount))
	return &domain.ExchangeOrder{ID: "open-1"}, nil
}

func (f *fakeVenue) hold(side domain.OrderSide, contracts decimal.Decimal) {
	ps, liq := domain.PositionSideLong, d("1").Sub(d(cmpOr(f.liqAway, "0.012")))
	if side == domain.OrderSideSell {
		ps, liq = domain.PositionSideShort, d("1").Add(d(cmpOr(f.liqAway, "0.012")))
	}
	f.pos = &base.ExchangePosition{
		// As a Bybit unified account reports an isolated position.
		Symbol: symbol, Side: ps, Contracts: contracts, MarginMode: "cross",
		EntryPrice: d("0.1"), MarkPrice: d("0.1"), LiquidationPrice: d("0.1").Mul(liq),
	}
	f.trades = append(f.trades, base.Trade{ID: "t-open", OrderID: "open-1", Side: side, Amount: contracts})
}

func (f *fakeVenue) FetchPosition(context.Context, string) (*base.ExchangePosition, error) {
	if f.pos != nil && f.takeAfter > 0 {
		if f.reads++; f.reads > f.takeAfter {
			mark := domain.ForcedLiquidation
			if f.unmarked {
				mark = ""
			}
			f.trades = append(f.trades, base.Trade{
				ID: "t-taken", OrderID: "venue-1", Side: closeSide(f.pos.Side), Amount: f.pos.Contracts, Forced: mark,
			})
			f.pos = nil
		}
	}
	if f.pos == nil {
		return nil, nil
	}
	p := *f.pos
	return &p, nil
}

func (f *fakeVenue) CloseMarketOrder(_ context.Context, _ string, side domain.OrderSide, amount float64, _ string) (*domain.ExchangeOrder, error) {
	f.calls = append(f.calls, "close "+string(side))
	if f.closeFail {
		return nil, errors.New("venue is down")
	}
	f.trades = append(f.trades, base.Trade{ID: "t-close", OrderID: "close-1", Side: side, Amount: decimal.NewFromFloat(amount)})
	f.pos = nil
	return &domain.ExchangeOrder{ID: "close-1"}, nil
}

func (f *fakeVenue) FetchTrades(context.Context, base.TradeQuery) ([]base.Trade, error) {
	return f.trades, nil
}

func (f *fakeVenue) FetchOrder(context.Context, string, string) (*domain.ExchangeOrder, error) {
	return &domain.ExchangeOrder{}, nil
}

type noReplies struct{}

func (noReplies) take(string) []reply { return nil }

func newTestApp(t *testing.T, stdin string, venues map[string]*fakeVenue, legs string) (*app, *bytes.Buffer) {
	t.Helper()
	parsed, err := parseLegs(legs)
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	return &app{
		o: options{
			command: "run", legs: parsed, symbol: symbol, leverage: 50, maxWait: time.Second,
			maxWallet: d("25"), outDir: t.TempDir(), config: "../../configs/config.yaml",
		},
		in:     bufio.NewReader(strings.NewReader(stdin)),
		out:    out,
		timing: timing{poll: time.Millisecond, progress: time.Hour, settle: time.Millisecond, fillPoll: time.Millisecond, fillWait: 20 * time.Millisecond},
		public: func(string) (publicVenue, error) { return fakePublic{doge()}, nil },
		private: func(cred domain.ExchangeCredential, g *orderguard.Guard) (venue, capturer, error) {
			return orderguard.Wrap(venues[cred.ExchangeID], g), noReplies{}, nil
		},
	}, out
}

func testCreds(ids ...string) map[string]domain.ExchangeCredential {
	out := map[string]domain.ExchangeCredential{}
	for _, id := range ids {
		out[id] = domain.ExchangeCredential{ExchangeID: id, APIKey: "key-" + id, APISecret: "secret-" + id}
	}
	return out
}

func results(t *testing.T, a *app, name string) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(a.o.outDir, "*", name))
	if err != nil || len(found) != 1 {
		t.Fatalf("results %s: %v, %v", name, found, err)
	}
	body, err := os.ReadFile(found[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestSizeLeg(t *testing.T) {
	spec := legSpec{Venue: "bybit", Side: domain.PositionSideLong}
	p, err := sizeLeg(spec, doge(), d("0.1"))
	if err != nil || !p.Contracts.Equal(d("55")) {
		t.Errorf("got %s contracts, %v; want 55, a tenth over the $5 floor", p.Contracts, err)
	}
	okx := domain.Market{Symbol: symbol, ContractSize: d("1000"), AmountStep: d("0.01"), MinAmount: d("0.01")}
	if p, err = sizeLeg(spec, okx, d("0.1")); err != nil || !p.Contracts.Equal(d("0.01")) {
		t.Errorf("got %s contracts, %v; want the smallest step", p.Contracts, err)
	}
	big := domain.Market{Symbol: "BTC/USDT:USDT", ContractSize: d("1"), AmountStep: d("0.001"), MinCost: d("100")}
	if _, err = sizeLeg(spec, big, d("100000")); err == nil {
		t.Error("an order over the limit was sized")
	}
}

func TestRunKeepsAMarkedLiquidationAndClosesTheOtherLeg(t *testing.T) {
	venues := map[string]*fakeVenue{"bybit": {id: "bybit", takeAfter: 3}, "okx": {id: "okx"}}
	a, out := newTestApp(t, "send\n", venues, "bybit:long,okx:short")
	if err := a.run(context.Background(), testCreds("bybit", "okx")); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	summary := results(t, a, "summary.txt")
	for _, want := range []string{
		"bybit long (closed by venue): OK: the venue's close is marked liquidation",
		"okx short (closed by probe): OK: the close by probe is not marked",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}
	if got := strings.Join(venues["bybit"].calls, ", "); got != "margin isolated 50, open buy" {
		t.Errorf("bybit calls: %s", got)
	}
	if got := strings.Join(venues["okx"].calls, ", "); got != "margin isolated 50, open sell, close buy" {
		t.Errorf("okx calls: %s", got)
	}
}

func TestRunSaysWhenAVenuesCloseIsNotMarked(t *testing.T) {
	venues := map[string]*fakeVenue{"binance": {id: "binance", takeAfter: 3, unmarked: true}}
	a, out := newTestApp(t, "send\n", venues, "binance:short")
	if err := a.run(context.Background(), testCreds("binance")); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := results(t, a, "summary.txt"); !strings.Contains(got, "NOT MARKED") {
		t.Errorf("summary:\n%s", got)
	}
}

func TestRunSendsNothingWhenRefused(t *testing.T) {
	for name, c := range map[string]struct {
		stdin string
		venue fakeVenue
	}{
		"not confirmed":      {stdin: "yes\n"},
		"a full wallet":      {stdin: "send\n", venue: fakeVenue{free: "1000"}},
		"an empty wallet":    {stdin: "send\n", venue: fakeVenue{free: "0"}},
		"a position is open": {stdin: "send\n", venue: fakeVenue{leftover: true}},
	} {
		v := c.venue
		v.id = "bybit"
		a, _ := newTestApp(t, c.stdin, map[string]*fakeVenue{"bybit": &v}, "bybit:long")
		if err := a.run(context.Background(), testCreds("bybit")); err == nil {
			t.Errorf("%s: no error", name)
		}
		if len(v.calls) != 0 {
			t.Errorf("%s: sent %v", name, v.calls)
		}
	}
}

func TestRunClosesAtOnceWhenTheLiquidationPriceIsFar(t *testing.T) {
	v := &fakeVenue{id: "bybit", liqAway: "0.5"}
	a, _ := newTestApp(t, "send\n", map[string]*fakeVenue{"bybit": v}, "bybit:long")
	err := a.run(context.Background(), testCreds("bybit"))
	if err == nil || !strings.Contains(err.Error(), "from the entry") {
		t.Fatalf("got %v", err)
	}
	if v.pos != nil {
		t.Error("the position was left open")
	}
}

func TestRunClosesEverythingWhenInterrupted(t *testing.T) {
	venues := map[string]*fakeVenue{"bybit": {id: "bybit"}, "okx": {id: "okx"}}
	a, out := newTestApp(t, "send\n", venues, "bybit:long,okx:short")
	a.o.maxWait = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := a.run(ctx, testCreds("bybit", "okx")); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if venues["bybit"].pos != nil || venues["okx"].pos != nil {
		t.Error("a position was left open")
	}
	if got := results(t, a, "summary.txt"); !strings.Contains(got, "interrupted") {
		t.Errorf("summary:\n%s", got)
	}
}

func TestRunSaysWhenItCannotClose(t *testing.T) {
	v := &fakeVenue{id: "bybit", closeFail: true}
	a, _ := newTestApp(t, "send\n", map[string]*fakeVenue{"bybit": v}, "bybit:long")
	a.o.maxWait = 5 * time.Millisecond
	if err := a.run(context.Background(), testCreds("bybit")); err == nil || !strings.Contains(err.Error(), "NOT FLAT") {
		t.Errorf("got %v", err)
	}
}

func TestParseOptions(t *testing.T) {
	for name, args := range map[string][]string{
		"no legs":               {"run"},
		"unknown venue":         {"run", "-legs", "gate:long"},
		"no side":               {"run", "-legs", "bybit"},
		"a venue twice":         {"run", "-legs", "bybit:long,bybit:short"},
		"too much leverage":     {"run", "-legs", "bybit:long", "-leverage", "100"},
		"gembo with one leg":    {"gembo", "-legs", "bybit:long"},
		"gembo with two longs":  {"gembo", "-legs", "bybit:long,okx:long"},
		"a week or more of age": {"collect", "-legs", "bybit:long", "-since", "200h"},
	} {
		if _, err := parseOptions(args, io.Discard); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestKeysComeFromLIQVariablesOnly(t *testing.T) {
	o, err := parseOptions([]string{"run", "-legs", "bybit:long"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CI_BYBIT_API_KEY": "k", "CI_BYBIT_API_SECRET": "s"}
	if _, err := credentials(o, func(k string) string { return env[k] }); err == nil {
		t.Error("the CI keys were read")
	}
	env = map[string]string{"LIQ_BYBIT_API_KEY": "k", "LIQ_BYBIT_API_SECRET": "s"}
	if _, err := credentials(o, func(k string) string { return env[k] }); err != nil {
		t.Error(err)
	}
}

type answer struct{ body string }

func (a answer) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(a.body))}, nil
}

// The recorder reaches into the guard's client, the adapter and CCXT, so a
// rename in any of them has to fail here.
func TestInstallReachesEveryAdapter(t *testing.T) {
	for _, id := range []string{"bybit", "binance", "okx", "whitebit"} {
		cred := domain.ExchangeCredential{ExchangeID: id, APIKey: "k", APISecret: "s", Passphrase: "p"}
		if _, _, err := privateAdapter(cred, nil); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestRecorderKeepsSignedTradingRepliesRedacted(t *testing.T) {
	r := &recorder{next: answer{`{"result":{"list":[{"execType":"BustTrade","uid":"123456","positionBalance":"9.5"}]}}`}}
	get := func(url, header string) {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if header != "" {
			req.Header.Set(header, "my-key")
		}
		resp, err := r.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		if body, err := io.ReadAll(resp.Body); err != nil || len(body) == 0 {
			t.Fatalf("the caller lost the body: %q, %v", body, err)
		}
	}
	signedURL := "https://api.example.test/v5/execution/list?symbol=DOGEUSDT&signature=abc&timestamp=1"
	get(signedURL, "X-BAPI-API-KEY")
	get(signedURL, "X-BAPI-API-KEY")
	get("https://api.example.test/v5/market/tickers", "X-BAPI-API-KEY")
	get("https://api.example.test/v5/account/wallet-balance", "X-BAPI-API-KEY")
	get(signedURL+"&x=1", "")

	got := r.take("trades")
	if len(got) != 1 || got[0].Request != "GET /v5/execution/list?symbol=DOGEUSDT" || got[0].Phase != "trades" {
		t.Fatalf("recorded %+v", got)
	}
	body := string(got[0].Body)
	if !strings.Contains(body, "BustTrade") || strings.Contains(body, "123456") || strings.Contains(body, "9.5") {
		t.Errorf("body: %s", body)
	}
}

func TestResultsNeverHoldAKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.json")
	err := writeJSON(path, map[string]string{"oops": "secret-bybit"}, testCreds("bybit"))
	if err == nil {
		t.Fatal("a secret was written")
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("the file exists")
	}
}

func TestRaisedConfigChangesTheLeverageAndOrderCapsAlone(t *testing.T) {
	out, err := raisedConfig("../../configs/config.yaml", t.TempDir(), 50)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(out)
	if err != nil {
		t.Fatal(err)
	}
	caps := cfg.OrderGuard.Caps[config.EnvCI]
	if caps.MaxLeverage != 50 || !caps.MaxOrderNotional.Equal(d("10")) || caps.MaxOpenPositions != 2 {
		t.Errorf("caps: %+v", caps)
	}
	before, _ := os.ReadFile("../../configs/config.yaml")
	after, _ := os.ReadFile(out)
	want := strings.NewReplacer("max_leverage: 2", "max_leverage: 50",
		`max_order_notional_usd: "12"`, `max_order_notional_usd: "10"`).Replace(string(before))
	if want != string(after) {
		t.Error("more than the leverage and order caps changed")
	}
}

func TestPairQuantity(t *testing.T) {
	plans := []legPlan{
		{legSpec: legSpec{Venue: "bybit"}, Contracts: d("55"), ContractSize: d("1"), Price: d("0.1")},
		{legSpec: legSpec{Venue: "okx"}, Contracts: d("0.01"), ContractSize: d("1000"), Price: d("0.1")},
	}
	qty, err := pairQuantity(plans, []decimal.Decimal{d("1"), d("10")})
	if err != nil || !qty.Equal(d("60")) {
		t.Errorf("got %s, %v; want 60", qty, err)
	}
}

// fakeGembo opens a position on the fake venues and records what
// position-manager would after one of them takes a leg.
type fakeGembo struct {
	venues  map[string]*fakeVenue
	sees    bool // it notices the liquidation
	refuses int  // preflight refusals before it opens
	pos     domain.Position
	opens   int
}

func (g *fakeGembo) Open(_ context.Context, req e2eprivate.OpenRequest) (domain.Position, error) {
	g.opens++
	if g.opens <= g.refuses {
		return domain.Position{}, errors.New("gembo positions open exited 1: api preflight_input (HTTP 400): market bybit/DOGE/USDT:USDT not found")
	}
	g.venues[req.Long].hold(domain.OrderSideBuy, req.Quantity)
	g.venues[req.Short].hold(domain.OrderSideSell, req.Quantity)
	g.pos = domain.Position{ID: "p1", Status: domain.PositionStatusOpen}
	return g.pos, nil
}

func (g *fakeGembo) Wait(context.Context, string, domain.PositionStatus, time.Duration) (domain.Position, error) {
	return g.pos, nil
}

func (g *fakeGembo) Show(context.Context, string) (domain.Position, []domain.ExchangeOrder, error) {
	if g.sees && g.venues["bybit"].pos == nil {
		g.venues["okx"].pos = nil // auto-close
		g.pos.Status, g.pos.CloseReason = domain.PositionStatusClosed, domain.CloseReasonLiquidated
		g.pos.Liquidations = []domain.LegLiquidation{{Leg: "long", Kind: domain.ForcedLiquidation, Whole: true}}
	}
	return g.pos, nil, nil
}

func (g *fakeGembo) Deal(context.Context, string) (domain.DealTrace, error) {
	var trace domain.DealTrace
	if g.sees {
		trace.Events = []domain.DealEvent{{Kind: domain.EventLiquidation}}
	}
	return trace, nil
}

func (g *fakeGembo) Close(context.Context, string) error {
	for _, v := range g.venues {
		v.pos = nil
	}
	g.pos.Status = domain.PositionStatusClosed
	return nil
}

func TestThroughGembo(t *testing.T) {
	for name, c := range map[string]struct {
		sees bool
		want []string
	}{
		"it sees the liquidation": {true, []string{"OK: the position records a liquidation", "OK: the close reason is liquidated", "OK: the other leg was closed"}},
		"it does not":             {false, []string{"WRONG: the position records no liquidation", "WRONG: auto-close left the position open", "WRONG: the deal has no liquidation_detected event"}},
	} {
		// The other leg is closed by Gembo in the same second, so the probe sees
		// both gone, as it did on the real run.
		venues := map[string]*fakeVenue{"bybit": {id: "bybit", takeAfter: 3}, "okx": {id: "okx", takeAfter: 3, unmarked: true}}
		a, out := newTestApp(t, "send\n", venues, "bybit:long,okx:short")
		g := &fakeGembo{venues: venues, sees: c.sees, refuses: 2}
		stopped := false
		a.startStack = func(_ context.Context, _ options, path string, creds []domain.ExchangeCredential) (stack, error) {
			if _, err := os.Stat(path); err != nil || len(creds) != 2 {
				t.Errorf("config %v, %d keys", err, len(creds))
			}
			return stack{gembo: g, logs: func() string { return "log" }, stop: func() { stopped = true }}, nil
		}
		if err := a.throughGembo(context.Background(), testCreds("bybit", "okx")); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		var report gemboReport
		if err := json.Unmarshal([]byte(results(t, a, "gembo-report.json")), &report); err != nil {
			t.Fatal(err)
		}
		for _, want := range c.want {
			if !strings.Contains(strings.Join(report.Findings, "\n"), want) {
				t.Errorf("%s: findings lack %q: %q", name, want, report.Findings)
			}
			if got := results(t, a, "summary.txt"); !strings.Contains(got, "gembo: "+want) {
				t.Errorf("%s: the summary lacks %q:\n%s", name, want, got)
			}
		}
		summary := results(t, a, "summary.txt")
		wantLegs := []string{"okx short (closed by gembo): OK: the close by gembo is not marked"}
		if c.sees {
			wantLegs = append(wantLegs, "bybit long (closed by venue): OK: the venue's close is marked liquidation")
		} else {
			wantLegs = append(wantLegs, "bybit long (closed by gembo): WRONG: a close by gembo is marked liquidation")
		}
		for _, want := range wantLegs {
			if !strings.Contains(summary, want) {
				t.Errorf("%s: the summary lacks %q:\n%s", name, want, summary)
			}
		}
		if !stopped || venues["bybit"].pos != nil || venues["okx"].pos != nil || g.opens != 3 {
			t.Errorf("%s: stopped %t, opens %d, or a position left", name, stopped, g.opens)
		}
		for _, v := range venues {
			for _, call := range v.calls {
				if strings.HasPrefix(call, "open ") {
					t.Errorf("%s: the probe itself sent %q on %s", name, call, v.id)
				}
			}
		}
	}
}
