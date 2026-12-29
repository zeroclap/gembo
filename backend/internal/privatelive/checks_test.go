package privatelive

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

const (
	symbol       = "DOGE/USDT:USDT"
	secondSymbol = "TRX/USDT:USDT"
)

var (
	testMarket   = Market{Symbol: symbol, Contracts: decimal.NewFromInt(50), ContractSize: decimal.NewFromInt(1)}
	secondMarket = Market{Symbol: secondSymbol, Contracts: decimal.NewFromInt(40), ContractSize: decimal.NewFromInt(1)}
)

// venue is an exchange that behaves, except where a field breaks it. It embeds a
// nil adapter: a call the checks are not expected to make panics.
type venue struct {
	base.PrivateExchange

	// What is broken.
	free             int64 // free USDT
	leftover         bool  // a position is open before the run
	hidePosition     bool  // FetchPosition never shows what is held
	acceptsNoopClose bool  // a reduce-only close with nothing to close succeeds
	partialStream    bool  // the stream reports only part of a fill
	silentOnMargin   bool  // the stream says nothing about added margin
	statesNoSettings bool  // a position states no margin mode or leverage
	snapshotDrops    int   // open positions missing from a new stream's first message
	secondTimesOut   bool  // the second order fills, and the call fails
	ledgerMovesMore  bool  // a trade's row moves margin on top of its fee
	crossOnly        bool  // cross margin, and no order is ever shown to be absent

	// One funding payment of an earlier run: what the funding history says of it,
	// and what the ledger says it moved. Empty for none.
	fundingSays, fundingMoved string

	mu      sync.Mutex
	held    decimal.Decimal                  // contracts of symbol
	second  decimal.Decimal                  // contracts of secondSymbol
	orders  map[string]*domain.ExchangeOrder // by client ID
	trades  []base.Trade
	updates chan []base.ExchangePosition
	sent    []string // every call that changes the account
}

func newVenue() *venue {
	return &venue{free: 100, fundingSays: "-0.0012", fundingMoved: "-0.0012", orders: map[string]*domain.ExchangeOrder{}}
}

var paidAt = time.Date(2026, 12, 9, 16, 0, 0, 0, time.UTC)

func (v *venue) fundingHistory(context.Context) ([]base.FundingHistoryEntry, error) {
	if v.fundingSays == "" {
		return nil, nil
	}
	return []base.FundingHistoryEntry{{
		Symbol: symbol, Currency: "USDT", Amount: decimal.RequireFromString(v.fundingSays), Timestamp: paidAt,
	}}, nil
}

func (v *venue) ID() string { return "bybit" }

// holding is what the account holds of a market.
func (v *venue) holding(market string) *decimal.Decimal {
	if market == secondSymbol {
		return &v.second
	}
	return &v.held
}

func (v *venue) open() []base.ExchangePosition {
	var out []base.ExchangePosition
	for _, market := range []string{symbol, secondSymbol} {
		if !v.holding(market).IsZero() {
			out = append(out, v.position(market))
		}
	}
	return out
}

func (v *venue) position(market string) base.ExchangePosition {
	p := base.ExchangePosition{
		Symbol: market, Side: domain.PositionSideLong, Contracts: *v.holding(market),
		EntryPrice: decimal.RequireFromString("0.12"), Leverage: decimal.NewFromInt(leverage), MarginMode: v.mode(),
	}
	if v.statesNoSettings {
		p.Leverage, p.MarginMode = decimal.Zero, ""
	}
	return p
}

func (v *venue) FetchBalance(context.Context) ([]base.Balance, error) {
	f := decimal.NewFromInt(v.free)
	return []base.Balance{{Currency: "USDT", Free: f, Total: f}}, nil
}

func (v *venue) FetchPositions(context.Context) ([]base.ExchangePosition, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.leftover {
		return []base.ExchangePosition{{Symbol: "BTC/USDT:USDT", Side: domain.PositionSideLong, Contracts: decimal.NewFromInt(1)}}, nil
	}
	return v.open(), nil
}

func (v *venue) FetchPosition(_ context.Context, market string) (*base.ExchangePosition, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.holding(market).IsZero() || v.hidePosition {
		return nil, nil
	}
	p := v.position(market)
	return &p, nil
}

func (v *venue) Positions(context.Context) (<-chan []base.ExchangePosition, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.updates = make(chan []base.ExchangePosition, 16)
	// The first message is what is open already, if anything is.
	if open := v.open(); len(open) > 0 {
		v.updates <- open[:max(len(open)-v.snapshotDrops, 0)]
	}
	return v.updates, nil
}

func (v *venue) SetMarginMode(context.Context, string, string, int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent = append(v.sent, "margin_mode")
	return nil
}

func (v *venue) TransferIsolatedMargin(context.Context, string, domain.PositionSide, float64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent = append(v.sent, "add_margin")
	if v.updates != nil && !v.silentOnMargin {
		v.updates <- []base.ExchangePosition{v.position(symbol)}
	}
	return nil
}

func (v *venue) fill(market string, side domain.OrderSide, amount decimal.Decimal, clientID string) *domain.ExchangeOrder {
	id := "order-" + strconv.Itoa(len(v.orders)+1)
	o := &domain.ExchangeOrder{
		ExchangeOrderID: id, ClientOrderID: clientID, Symbol: market, Side: side,
		FilledQty: amount, AveragePrice: decimal.RequireFromString("0.12"), Status: "closed",
	}
	v.orders[clientID] = o
	v.trades = append(v.trades, base.Trade{
		ID: "t-" + id, OrderID: id, Symbol: market, Side: side, Price: o.AveragePrice, Amount: amount,
		FeeCost: decimal.RequireFromString("0.003"), FeeCurrency: "USDT", Timestamp: time.Now(),
	})
	if v.updates != nil {
		p := v.position(market)
		if v.partialStream {
			p.Contracts = p.Contracts.Div(decimal.NewFromInt(5))
		}
		v.updates <- []base.ExchangePosition{p}
	}
	return o
}

func (v *venue) CreateMarketOrder(_ context.Context, market string, side domain.OrderSide, amount float64, clientID string) (*domain.ExchangeOrder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent = append(v.sent, "open")
	*v.holding(market) = decimal.NewFromFloat(amount)
	o := v.fill(market, side, *v.holding(market), clientID)
	if market == secondSymbol && v.secondTimesOut {
		return nil, context.DeadlineExceeded
	}
	return o, nil
}

func (v *venue) CloseMarketOrder(_ context.Context, market string, side domain.OrderSide, amount float64, clientID string) (*domain.ExchangeOrder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent = append(v.sent, "close")
	if v.holding(market).IsZero() && !v.acceptsNoopClose {
		return nil, base.ErrPositionAlreadyClosed
	}
	*v.holding(market) = decimal.Zero
	return v.fill(market, side, decimal.NewFromFloat(amount), clientID), nil
}

func (v *venue) FetchOrder(_ context.Context, id, _ string) (*domain.ExchangeOrder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, o := range v.orders {
		if o.ExchangeOrderID == id {
			return o, nil
		}
	}
	return nil, base.ErrOrderNotFound
}

func (v *venue) FetchOrderByClientID(_ context.Context, clientID, _ string) (*domain.ExchangeOrder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if o, ok := v.orders[clientID]; ok {
		return o, nil
	}
	if v.crossOnly {
		return nil, errors.New("the venue lists no such order, which proves nothing")
	}
	return nil, base.ErrOrderNotFound
}

func (v *venue) mode() string {
	if v.crossOnly {
		return "cross"
	}
	return marginMode
}

func (v *venue) FetchTrades(_ context.Context, q base.TradeQuery) ([]base.Trade, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []base.Trade
	for _, t := range v.trades {
		if q.OrderID == "" || t.OrderID == q.OrderID {
			out = append(out, t)
		}
	}
	return out, nil
}

func (v *venue) FetchLedger(_ context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var page base.LedgerPage
	for _, t := range v.trades {
		change := t.FeeCost.Neg()
		if v.ledgerMovesMore {
			change = change.Sub(decimal.RequireFromString("2.75"))
		}
		page.Entries = append(page.Entries, base.LedgerEntry{
			Key: t.ID, Type: "TRADE", Symbol: t.Symbol, Currency: "USDT",
			Change: change, Fee: t.FeeCost.Neg(), Timestamp: t.Timestamp,
		})
	}
	if v.fundingMoved != "" && !paidAt.Before(q.Since) && (q.Until.IsZero() || paidAt.Before(q.Until)) {
		page.Entries = append(page.Entries, base.LedgerEntry{
			Key: "funding", Type: "SETTLEMENT", Symbol: symbol, Currency: "USDT",
			Funding: decimal.RequireFromString(v.fundingMoved), Timestamp: paidAt,
		})
	}
	return page, nil
}

// testConfig is the configuration the job runs with, so that the caps are the
// real ones.
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("../../configs/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// runChecks runs the checks on v behind a real guard, and returns each check's
// outcome by name.
func runChecks(t *testing.T, v *venue, with ...func(*Account)) map[string]error {
	t.Helper()
	price := decimal.RequireFromString("0.12")
	guard, approve, err := newGuard(testConfig(t), "bybit", func(context.Context, string) (*domain.Ticker, error) {
		return &domain.Ticker{Symbol: symbol, Bid: price, Ask: price, Price: price}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	results := map[string]error{}
	account := Account{
		Client:         orderguard.Wrap(v, guard),
		Approve:        approve,
		FundingHistory: v.fundingHistory,
		Pick:           func(context.Context) (Market, error) { return testMarket, nil },
	}
	for _, set := range with {
		set(&account)
	}
	Run(context.Background(), account, Timing{
		Poll: time.Millisecond, Venue: 20 * time.Millisecond, Stream: 200 * time.Millisecond,
		Ledger: 20 * time.Millisecond,
	}, func(name string, check func() error) {
		results[name] = check()
	})
	return results
}

func failed(results map[string]error) []string {
	var out []string
	for name, err := range results {
		if err != nil && !errors.Is(err, ErrNotRun) && !errors.Is(err, ErrNothingToCheck) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// A venue with cross margin only, which cannot be shown to hold no order under a
// client order ID (WhiteBIT, issue #337): no margin is added, and a lookup of an
// order that was never sent has to fail without saying there is none.
func TestRunOnACrossMarginVenue(t *testing.T) {
	v := newVenue()
	v.crossOnly = true
	results := runChecks(t, v, func(a *Account) { a.MarginMode, a.AbsenceUnprovable = "cross", true })
	if got := failed(results); len(got) != 0 {
		t.Errorf("failed: %v: %v", got, results)
	}
	if !errors.Is(results["TransferIsolatedMargin_add"], ErrNothingToCheck) {
		t.Errorf("TransferIsolatedMargin_add = %v, want nothing to check", results["TransferIsolatedMargin_add"])
	}
	if slices.Contains(v.sent, "add_margin") {
		t.Error("margin was added")
	}

	// A venue that answers that there is no such order is not one of these.
	wrong := runChecks(t, newVenue(), func(a *Account) { a.AbsenceUnprovable = true })
	if wrong["FetchOrderByClientID_unknown"] == nil {
		t.Error("FetchOrderByClientID_unknown passed on ErrOrderNotFound")
	}
}

func TestRunPassesOnAVenueThatBehaves(t *testing.T) {
	v := newVenue()
	results := runChecks(t, v)
	for name, err := range results {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// One check for each call issue #73 lists.
	for _, name := range []string{
		"FetchBalance", "FetchPosition_open", "FetchPositions_open", "SetMarginMode", "TransferIsolatedMargin_add",
		"CreateOrder_market", "FetchOrder_by_id", "FetchOrderByClientID", "CloseOrder_reduce_only",
		"WatchPositions", "FetchFundingHistory", "FetchTrades", "FetchTrades_symbol", "FetchLedger", "flat_at_end",
	} {
		if _, ran := results[name]; !ran {
			t.Errorf("no check named %s", name)
		}
	}
	if !v.held.IsZero() {
		t.Error("the account is not flat")
	}
}

func TestRunSendsNothingToAnAccountThatIsNotReady(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks func(*venue)
		check  string
	}{
		"a position is already open": {func(v *venue) { v.leftover = true }, "FetchPositions_flat_at_start"},
		"too little money":           {func(v *venue) { v.free = 9 }, "FetchBalance"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVenue()
			tc.breaks(v)
			results := runChecks(t, v)
			if got := failed(results); !slices.Equal(got, []string{tc.check}) {
				t.Errorf("failed checks %v, want %s", got, tc.check)
			}
			if len(v.sent) != 0 {
				t.Errorf("sent %v, want nothing", v.sent)
			}
		})
	}
}

func TestRunEndsFlatWhenACheckFails(t *testing.T) {
	v := newVenue()
	v.hidePosition = true
	results := runChecks(t, v)
	if results["FetchPosition_open"] == nil {
		t.Error("FetchPosition_open passed with no position shown")
	}
	if !errors.Is(results["TransferIsolatedMargin_add"], ErrNotRun) {
		t.Errorf("TransferIsolatedMargin_add = %v, want not run", results["TransferIsolatedMargin_add"])
	}
	if !v.held.IsZero() {
		t.Error("the account is not flat")
	}
}

func TestRunFailsAVenueThatTakesACloseWithNothingToClose(t *testing.T) {
	v := newVenue()
	v.acceptsNoopClose = true
	if got := failed(runChecks(t, v)); !slices.Contains(got, "CloseOrder_nothing_to_close") {
		t.Errorf("failed checks %v, want CloseOrder_nothing_to_close among them", got)
	}
}

// The updates of an order filled in parts arrive together and only the first is
// delivered, so the stream has until the margin is added to show the position.
func TestWatchPositionsTakesTheReportOfTheAddedMargin(t *testing.T) {
	v := newVenue()
	v.partialStream = true
	if err := runChecks(t, v)["WatchPositions"]; err != nil {
		t.Errorf("WatchPositions: %v", err)
	}
}

func TestWatchPositionsFailsOnAStreamThatNeverShowsThePosition(t *testing.T) {
	v := newVenue()
	v.partialStream, v.silentOnMargin = true, true
	err := runChecks(t, v)["WatchPositions"]
	if err == nil || !strings.Contains(err.Error(), "10 contracts, want 50") {
		t.Errorf("WatchPositions = %v, want a failure that says what was reported", err)
	}
}

// A venue whose position does not state them has them read elsewhere.
func TestSettingsInForceAreReadFromTheVenue(t *testing.T) {
	for name, tc := range map[string]struct {
		leverage int64
		passes   bool
	}{
		"as set":          {leverage, true},
		"never took hold": {10, false},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVenue()
			v.statesNoSettings = true
			results := runChecks(t, v, func(a *Account) {
				a.Settings = func(context.Context, base.ExchangePosition) (string, decimal.Decimal, error) {
					return marginMode, decimal.NewFromInt(tc.leverage), nil
				}
			})
			if err := results["SetMarginMode_in_force"]; (err == nil) != tc.passes {
				t.Errorf("SetMarginMode_in_force = %v, want a pass: %v", err, tc.passes)
			}
		})
	}
	v := newVenue()
	v.statesNoSettings = true
	if runChecks(t, v)["SetMarginMode_in_force"] == nil {
		t.Error("SetMarginMode_in_force passed on a position that states nothing")
	}
}

func TestGuardHoldsTheCICaps(t *testing.T) {
	price := decimal.NewFromInt(1)
	_, approve, err := newGuard(testConfig(t), "bybit", func(context.Context, string) (*domain.Ticker, error) {
		return &domain.Ticker{Symbol: symbol, Bid: price, Ask: price, Price: price}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := orderguard.WithPath(context.Background(), orderguard.PathOperator)
	// In order: what is approved counts against what is asked for next.
	for _, step := range []struct {
		market, usdt string
		refusedBy    orderguard.Rule // empty for an approval
	}{
		{"A", "13", orderguard.RuleOrderNotional},
		{"A", "12", ""},
		{"B", "8", ""}, // 20 on the venue, which is its cap
		{"B", "0.01", orderguard.RuleVenueGross},
		{"C", "1", orderguard.RuleOpenPositions},
		{"A", "6", orderguard.RuleLegNotional},
	} {
		m := Market{Symbol: step.market, ContractSize: decimal.NewFromInt(1)}
		_, err := approve(ctx, m, decimal.RequireFromString(step.usdt))
		var refused *orderguard.Refusal
		switch {
		case step.refusedBy == "" && err != nil:
			t.Errorf("%s USDT on %s was refused: %v", step.usdt, step.market, err)
		case step.refusedBy != "" && (!errors.As(err, &refused) || refused.Rule != step.refusedBy):
			t.Errorf("%s USDT on %s = %v, want a refusal by %s", step.usdt, step.market, err, step.refusedBy)
		}
	}
}

// A row of a trade that moves more than its parts add up to leaves the position
// with no ledger verdict.
func TestALedgerRowThatItsPartsDoNotExplainFails(t *testing.T) {
	v := newVenue()
	v.ledgerMovesMore = true
	err := runChecks(t, v)["FetchLedger"]
	if err == nil || !strings.Contains(err.Error(), "neither price P&L, funding nor a fee") {
		t.Errorf("got %v, want a failure that names the unexplained amount", err)
	}
}

// The history's amount is what Gembo books, so it has to have the ledger's sign.
func TestFundingSignIsReadAgainstTheLedger(t *testing.T) {
	for name, tc := range map[string]struct {
		says, moved string
		fails       string // in the failure
		skipped     bool
	}{
		"received":                   {says: "0.0012", moved: "0.0012"},
		"paid":                       {says: "-0.0012", moved: "-0.0012"},
		"read through a float":       {says: "0.0012000000000000001", moved: "0.0012"},
		"inverted":                   {says: "0.0012", moved: "-0.0012", fails: "the sign is inverted"},
		"another amount":             {says: "0.0012", moved: "0.0034", fails: "says 0.0012 for"},
		"never paid":                 {skipped: true},
		"the ledger has no such row": {says: "0.0012", skipped: true},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVenue()
			v.fundingSays, v.fundingMoved = tc.says, tc.moved
			err := runChecks(t, v)["FetchFundingHistory_sign"]
			switch {
			case tc.skipped:
				if !errors.Is(err, ErrNothingToCheck) {
					t.Errorf("got %v, want nothing to check", err)
				}
			case tc.fails != "":
				if err == nil || !strings.Contains(err.Error(), tc.fails) {
					t.Errorf("got %v, want a failure that says %q", err, tc.fails)
				}
			case err != nil:
				t.Errorf("got %v, want a pass", err)
			}
		})
	}
}

// withSecond asks for the second position, and collects the notes.
func withSecond(notes *[]string) func(*Account) {
	return func(a *Account) {
		a.Second = func(context.Context, Market) (Market, error) { return secondMarket, nil }
		a.Note = func(text string) { *notes = append(*notes, text) }
	}
}

func TestTwoPositionsOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		drops int
		note  string // empty when the check fails
	}{
		"the first message holds both": {0, "held 2 of the 2"},
		"it holds one":                 {1, "held 1 of the 2"},
		"it holds neither":             {2, ""},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVenue()
			v.snapshotDrops = tc.drops
			var notes []string
			results := runChecks(t, v, withSecond(&notes))
			var want []string
			if tc.note == "" {
				want = []string{"WatchPositions_two_open"}
			}
			if got := failed(results); !slices.Equal(got, want) {
				t.Errorf("failed checks %v, want %v: %v", got, want, results)
			}
			for _, check := range []string{"CreateOrder_second_position", "CloseOrder_second_position", "CloseOrder_reduce_only", "flat_at_end"} {
				if err, ran := results[check]; !ran || err != nil {
					t.Errorf("%s: ran %v, %v", check, ran, err)
				}
			}
			if tc.note != "" && (len(notes) != 1 || !strings.Contains(notes[0], tc.note)) {
				t.Errorf("notes %q, want one that says %q", notes, tc.note)
			}
			if !v.held.IsZero() || !v.second.IsZero() {
				t.Error("the account is not flat")
			}
		})
	}
}

// A call that fails may still have opened the position, so it is closed.
func TestASecondOrderThatTimesOutIsClosed(t *testing.T) {
	v := newVenue()
	v.secondTimesOut = true
	var notes []string
	results := runChecks(t, v, withSecond(&notes))
	if got := failed(results); !slices.Equal(got, []string{"CreateOrder_second_position"}) {
		t.Errorf("failed checks %v, want CreateOrder_second_position alone", got)
	}
	if !errors.Is(results["WatchPositions_two_open"], ErrNotRun) {
		t.Errorf("WatchPositions_two_open = %v, want not run", results["WatchPositions_two_open"])
	}
	if !v.second.IsZero() {
		t.Error("the second position is still open")
	}
}

func TestNoSecondPositionUnlessAskedFor(t *testing.T) {
	results := runChecks(t, newVenue())
	if _, ran := results["CreateOrder_second_position"]; ran {
		t.Error("a second position was opened")
	}
}
