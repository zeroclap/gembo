package positionmanager

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

type fakePnLStore struct {
	mu        sync.Mutex
	positions *mockPositionStore // whose order IDs are claimed
	fills     []domain.Fill
	reports   map[string]domain.PositionPnL
	offers    map[string]*domain.Offer // of each position's deal
}

var _ store.PnLStore = (*fakePnLStore)(nil)

func (s *fakePnLStore) SaveFill(_ context.Context, f *domain.Fill) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.fills {
		old := &s.fills[i]
		if old.UserID == f.UserID && old.ExchangeID == f.ExchangeID && old.Symbol == f.Symbol && old.TradeID == f.TradeID {
			if !old.FeePrice.IsPositive() {
				old.FeePrice, old.FeePriceSource = f.FeePrice, f.FeePriceSource
			}
			return nil
		}
	}
	s.fills = append(s.fills, *f)
	return nil
}

func (s *fakePnLStore) ListFills(_ context.Context, userID, positionID string) ([]domain.Fill, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Fill
	for _, f := range s.fills {
		if f.UserID == userID && f.PositionID == positionID {
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *fakePnLStore) PositionOffer(_ context.Context, _, positionID string) (*domain.Offer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.offers[positionID], nil
}

func (s *fakePnLStore) ClaimedTrades(_ context.Context, userID, exchangeID, symbol string) (map[string]bool, map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	orderIDs, tradeIDs := map[string]bool{}, map[string]bool{}
	for _, o := range s.positions.orders {
		if o.UserID == userID && o.ExchangeID == exchangeID && o.Symbol == symbol && o.ExchangeOrderID != "" {
			orderIDs[o.ExchangeOrderID] = true
		}
	}
	for _, f := range s.fills {
		if f.UserID == userID && f.ExchangeID == exchangeID && f.Symbol == symbol {
			tradeIDs[f.TradeID] = true
		}
	}
	return orderIDs, tradeIDs, nil
}

func (s *fakePnLStore) SavePositionPnL(_ context.Context, _ string, r *domain.PositionPnL) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports[r.PositionID] = *r
	return nil
}

func (s *fakePnLStore) ListPositionPnL(context.Context, string) ([]domain.PositionPnL, error) {
	return nil, nil
}

func (s *fakePnLStore) PositionsNeedingPnL(context.Context, time.Time) ([]domain.PositionRef, error) {
	return nil, nil
}

func (s *fakePnLStore) report(positionID string) (domain.PositionPnL, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reports[positionID]
	return r, ok
}

// fillFixture is a closed position, long on bybit and short on okx in contracts
// of 0.01, with the four orders that opened and closed it and the venues' trades.
type fillFixture struct {
	trader   *Trader
	ps       *mockPositionStore
	pnl      *fakePnLStore
	bybit    *mockTradingExchange
	okx      *mockTradingExchange
	position *domain.Position
	at       time.Time
}

var fillRef = domain.PositionRef{UserID: "test-user-id", PositionID: "pos-1"}

func newFillFixture(t *testing.T) *fillFixture {
	t.Helper()
	at := time.Now().UTC().Add(-time.Hour)
	closed := at.Add(30 * time.Minute)
	p := newOpenPosition()
	p.Status, p.OpenedAt, p.ClosedAt = domain.PositionStatusClosed, &at, &closed
	p.LongContractSize, p.ShortContractSize = dec("1"), dec("0.01")
	p.LongFilledQty, p.ShortFilledQty = dec("1"), dec("100")

	f := &fillFixture{
		ps:       newMockPositionStore(),
		bybit:    &mockTradingExchange{id: "bybit"},
		okx:      &mockTradingExchange{id: "okx"},
		position: p,
		at:       at,
	}
	f.ps.positions[p.ID] = p
	f.pnl = &fakePnLStore{positions: f.ps, reports: map[string]domain.PositionPnL{}}
	f.trader = newTestTrader(f.ps, f.bybit, f.okx)
	f.trader.pnl = f.pnl

	f.order("long", "open", "1", "L1")
	f.order("short", "open", "100", "S1")
	f.trade(f.bybit, "t1", "L1", domain.OrderSideBuy, "1", "100", "0.1")
	f.trade(f.okx, "t2", "S1", domain.OrderSideSell, "40", "102", "0.04")
	f.trade(f.okx, "t3", "S1", domain.OrderSideSell, "60", "102", "0.06")
	return f
}

func (f *fillFixture) order(leg, action, qty, venueID string) {
	o := orderIntent(f.position, leg, action, dec(qty))
	o.CreatedAt = f.at
	o.ExchangeOrderID, o.Status, o.FilledQty = venueID, "closed", dec(qty)
	_ = f.ps.CreateOrder(context.Background(), &o)
}

func (f *fillFixture) trade(ex *mockTradingExchange, id, orderID string, side domain.OrderSide, amount, price, fee string) {
	ex.trades = append(ex.trades, base.Trade{
		ID: id, OrderID: orderID, Symbol: f.position.Symbol, Side: side,
		Amount: dec(amount), Price: dec(price), FeeCost: dec(fee), FeeCurrency: "USDT",
		Liquidity: "taker", Timestamp: f.at.Add(time.Second),
	})
}

func (f *fillFixture) closeBoth() {
	f.order("long", "close", "1", "L2")
	f.order("short", "close", "100", "S2")
	f.trade(f.bybit, "t4", "L2", domain.OrderSideSell, "1", "110", "0.1")
	f.trade(f.okx, "t5", "S2", domain.OrderSideBuy, "100", "108", "0.1")
}

func (f *fillFixture) sync(t *testing.T) domain.PositionPnL {
	t.Helper()
	report, err := f.trader.syncPnL(context.Background(), fillRef)
	if err != nil {
		t.Fatalf("syncPnL: %v", err)
	}
	if report == nil {
		t.Fatal("syncPnL returned no report")
	}
	stored, ok := f.pnl.report(fillRef.PositionID)
	if !ok || !stored.Net.Equal(report.Net) || stored.Complete != report.Complete {
		t.Fatalf("stored report = %+v, returned %+v", stored, report)
	}
	return *report
}

func TestSyncPnLRecordsEachOrdersTrades(t *testing.T) {
	f := newFillFixture(t)
	f.closeBoth()

	got := f.sync(t)

	if !got.Complete {
		t.Fatalf("incomplete: %v", got.Issues)
	}
	// 10 on the long leg, -6 on the short one, 0.4 of fees.
	if !got.PricePnL.Equal(dec("4")) || !got.Fees.Equal(dec("0.4")) || !got.Net.Equal(dec("3.6")) {
		t.Errorf("price %s fees %s net %s", got.PricePnL, got.Fees, got.Net)
	}
	if len(f.pnl.fills) != 5 {
		t.Fatalf("stored %d fills, want 5", len(f.pnl.fills))
	}
	for _, fill := range f.pnl.fills {
		wantSize := dec("1")
		if fill.Leg == "short" {
			wantSize = dec("0.01")
		}
		if fill.OrderID == "" || fill.ExchangeOrderID == "" || fill.Liquidity != "taker" || !fill.ContractSize.Equal(wantSize) {
			t.Errorf("fill %s = %+v", fill.TradeID, fill)
		}
	}
	q := f.bybit.tradeQueries[0]
	if q.OrderID != "L1" || q.Symbol != f.position.Symbol || !q.Since.Equal(f.at.Add(-time.Minute)) {
		t.Errorf("first query = %+v", q)
	}

	// A second look asks the venues for nothing.
	asked := len(f.bybit.tradeQueries) + len(f.okx.tradeQueries)
	f.sync(t)
	if again := len(f.bybit.tradeQueries) + len(f.okx.tradeQueries); again != asked || len(f.pnl.fills) != 5 {
		t.Errorf("second sync: %d queries, %d fills", again-asked, len(f.pnl.fills))
	}
}

// The venue closed the long leg itself; Gembo's own close of it was turned down
// as already closed, and it closed the short one. The venue's close is found in
// the symbol's trades.
func TestSyncPnLFindsTheClosingTradesOfALegClosedAtTheVenue(t *testing.T) {
	f := newFillFixture(t)
	f.position.CloseReason = domain.CloseReasonAutoClose
	refused := orderIntent(f.position, "long", "close", dec("1"))
	refused.Status = "closed"
	_ = f.ps.CreateOrder(context.Background(), &refused)
	f.order("short", "close", "100", "S2")
	f.trade(f.okx, "t5", "S2", domain.OrderSideBuy, "100", "108", "0.1")

	// Not this leg's close: a buy, an order Gembo sent for another position, and
	// a trade another position already holds.
	f.trade(f.bybit, "buy", "manual-1", domain.OrderSideBuy, "1", "90", "0.1")
	other := domain.ExchangeOrder{
		UserID: fillRef.UserID, PositionID: "pos-0", ExchangeID: "bybit",
		Symbol: f.position.Symbol, ExchangeOrderID: "other-order",
	}
	_ = f.ps.CreateOrder(context.Background(), &other)
	f.trade(f.bybit, "theirs", "other-order", domain.OrderSideSell, "1", "1", "0.1")
	_ = f.pnl.SaveFill(context.Background(), &domain.Fill{
		UserID: fillRef.UserID, PositionID: "pos-0", ExchangeID: "bybit",
		Symbol: f.position.Symbol, TradeID: "taken",
	})
	f.trade(f.bybit, "taken", "manual-2", domain.OrderSideSell, "1", "1", "0.1")
	// Nor a sell made after the position was closed.
	f.trade(f.bybit, "later", "manual-4", domain.OrderSideSell, "1", "1", "0.1")
	f.bybit.trades[len(f.bybit.trades)-1].Timestamp = f.position.ClosedAt.Add(time.Hour)
	// Half as large again as what the leg held.
	f.trade(f.bybit, "venue-close", "manual-3", domain.OrderSideSell, "1.5", "90", "0.3")

	got := f.sync(t)

	if !got.Complete {
		t.Fatalf("incomplete: %v", got.Issues)
	}
	fills, _ := f.pnl.ListFills(context.Background(), fillRef.UserID, fillRef.PositionID)
	var found []domain.Fill
	for _, fill := range fills {
		if fill.OrderID == "" {
			found = append(found, fill)
		}
	}
	if len(found) != 1 || found[0].TradeID != "venue-close" || found[0].Action != "close" ||
		!found[0].Qty.Equal(dec("1")) || !found[0].FeeCost.Equal(dec("0.2")) {
		t.Fatalf("fills with no order = %+v", found)
	}
	if !got.Long.PricePnL.Equal(dec("-10")) || !got.Net.Equal(dec("-16.5")) {
		t.Errorf("long price %s net %s", got.Long.PricePnL, got.Net)
	}
}

// A leg that left the venue is not searched for while an order of Gembo's on it
// still lacks fills: its trades are likely the ones missing.
func TestSyncPnLWaitsForItsOwnOrdersBeforeLookingElsewhere(t *testing.T) {
	f := newFillFixture(t)
	f.order("long", "close", "1", "L2") // the venue does not list its trade yet
	f.order("short", "close", "100", "S2")
	f.trade(f.okx, "t5", "S2", domain.OrderSideBuy, "100", "108", "0.1")
	f.trade(f.bybit, "manual", "manual-1", domain.OrderSideSell, "1", "90", "0.1")

	got := f.sync(t)

	if got.Complete || len(f.pnl.fills) != 4 {
		t.Fatalf("complete = %v with %d fills: %v", got.Complete, len(f.pnl.fills), got.Issues)
	}
	for _, q := range f.bybit.tradeQueries {
		if q.OrderID == "" {
			t.Errorf("searched the symbol's trades: %+v", q)
		}
	}
}

// While a size increase runs, its fills are more than the position holds. That
// is not a close, so an unrelated sell is not taken for one.
func TestSyncPnLLooksForNoCloseDuringASizeChange(t *testing.T) {
	f := newFillFixture(t)
	f.position.Status, f.position.ClosedAt = domain.PositionStatusOpen, nil
	f.order("long", "open", "1", "L3") // filled, not yet on the position
	f.trade(f.bybit, "t6", "L3", domain.OrderSideBuy, "1", "100", "0.1")
	f.trade(f.bybit, "manual", "manual-1", domain.OrderSideSell, "1", "90", "0.1")
	release := f.trader.holdPosition(f.position.ID)

	f.sync(t)
	for _, fill := range f.pnl.fills {
		if fill.TradeID == "manual" {
			t.Fatalf("an unrelated sell was recorded as a close: %+v", fill)
		}
	}

	f.position.LongFilledQty = dec("2")
	release()
	if got := f.sync(t); !got.Complete {
		t.Errorf("after the size change: %v", got.Issues)
	}
}

func TestSyncPnLPricesAFeeChargedInAnotherCurrency(t *testing.T) {
	f := newFillFixture(t)
	f.closeBoth()
	f.bybit.trades[0].FeeCurrency, f.bybit.trades[0].FeeCost = "BNB", dec("0.001")
	prices := f.trader.marketStore.(*mockMarketStore)
	// A price from long after the fill says nothing about it.
	prices.tickers["bybit:BNB/USDT:USDT"] = &domain.Ticker{Price: dec("900"), ReceivedAt: f.at.Add(time.Hour)}

	got := f.sync(t)
	if got.Complete || got.Long.UnconvertedFees["BNB"].IsZero() {
		t.Fatalf("complete = %v, unconverted = %v", got.Complete, got.Long.UnconvertedFees)
	}

	// Found later, the price is added to the stored fill.
	prices.tickers["bybit:BNB/USDT:USDT"] = &domain.Ticker{Price: dec("600"), ReceivedAt: f.at.Add(time.Minute)}
	got = f.sync(t)
	if !got.Complete || !got.Long.Fees.Equal(dec("0.7")) {
		t.Fatalf("complete = %v long fees %s: %v", got.Complete, got.Long.Fees, got.Issues)
	}
	for _, fill := range f.pnl.fills {
		if fill.TradeID == "t1" && (!fill.FeePrice.Equal(dec("600")) || !strings.Contains(fill.FeePriceSource, "BNB/USDT:USDT")) {
			t.Errorf("fee price %s from %q", fill.FeePrice, fill.FeePriceSource)
		}
	}
}

func TestSyncPnLStoresWhatItKnowsWhenAVenueCannotBeAsked(t *testing.T) {
	f := newFillFixture(t)
	f.closeBoth()
	f.okx.tradesErr = errors.New("venue down")
	f.okx.trades = nil

	report, err := f.trader.syncPnL(context.Background(), fillRef)

	if err == nil || report == nil || report.Complete {
		t.Fatalf("report = %+v err = %v", report, err)
	}
	if stored, ok := f.pnl.report(fillRef.PositionID); !ok || stored.Complete || !stored.Long.PricePnL.Equal(dec("10")) {
		t.Errorf("stored = %+v", stored)
	}
}

func TestSyncPnLSkipsAPositionNothingWasSentFor(t *testing.T) {
	f := newFillFixture(t)
	f.ps.orders = nil
	dry := orderIntent(f.position, "long", "open", dec("1"))
	dry.Status = dryRunStatus
	_ = f.ps.CreateOrder(context.Background(), &dry)

	report, err := f.trader.syncPnL(context.Background(), fillRef)

	if err != nil || report != nil || len(f.bybit.tradeQueries) != 0 || len(f.pnl.reports) != 0 {
		t.Fatalf("report = %v err = %v queries = %d", report, err, len(f.bybit.tradeQueries))
	}
}

// publishOnSubscribe answers a pattern subscription with one message.
func publishOnSubscribe(t *testing.T, channel, payload string) *goredis.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	bulk := func(parts ...string) string {
		out := fmt.Sprintf("*%d\r\n", len(parts))
		for _, p := range parts {
			out += fmt.Sprintf("$%d\r\n%s\r\n", len(p), p)
		}
		return out
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				r := bufio.NewReader(conn)
				line := func() string {
					l, _ := r.ReadString('\n')
					return strings.TrimSuffix(l, "\r\n")
				}
				for {
					head := line()
					if !strings.HasPrefix(head, "*") {
						return
					}
					n, _ := strconv.Atoi(head[1:])
					args := make([]string, 0, n)
					for range n {
						line() // the length
						args = append(args, line())
					}
					switch strings.ToLower(args[0]) {
					case "psubscribe":
						_, _ = io.WriteString(conn, fmt.Sprintf("*3\r\n$10\r\npsubscribe\r\n$%d\r\n%s\r\n:1\r\n", len(args[1]), args[1]))
						if args[1] == rediskey.UserPositionUpdatesPattern() {
							_, _ = io.WriteString(conn, bulk("pmessage", args[1], channel, payload))
						}
					case "hello", "client":
						_, _ = io.WriteString(conn, "-ERR unknown command\r\n")
					default:
						_, _ = io.WriteString(conn, "+OK\r\n")
					}
				}
			}()
		}
	}()
	rc := goredis.NewClient(&goredis.Options{Addr: ln.Addr().String(), DisableIdentity: true})
	t.Cleanup(func() { _ = rc.Close() })
	return rc
}

func TestFillSyncActsOnAPositionUpdate(t *testing.T) {
	f := newFillFixture(t)
	f.closeBoth()
	f.trader.redis = publishOnSubscribe(t, rediskey.UserPositionUpdates(fillRef.UserID), fillRef.PositionID)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.trader.runFillSync(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if report, ok := f.pnl.report(fillRef.PositionID); ok {
			if !report.Complete {
				t.Errorf("incomplete: %v", report.Issues)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no P&L was stored for the updated position")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The one order that reconciliation sends to open is recorded like any other, so
// that its fills are collected.
func TestReconcileRecordsTheOrderThatReopensTheShort(t *testing.T) {
	ps := newMockPositionStore()
	p := stuckOpening()
	ps.positions[p.ID] = p
	long, short := faultyVenues()
	long.fetchedPosition, short.fetchedPosition = venueHolds("0.1"), venueHolds("0.07")
	short.closesAll = true
	tr := newTestTrader(ps, long, short)

	if err := tr.recoverStuckOpening(context.Background()); err != nil {
		t.Fatal(err)
	}

	var reopened []domain.ExchangeOrder
	for _, o := range ps.orders {
		if o.Leg == "short" && o.Action == "open" {
			reopened = append(reopened, o)
		}
	}
	if len(reopened) != 1 {
		t.Fatalf("short open records = %+v", ps.orders)
	}
	o := reopened[0]
	if o.ExchangeOrderID == "" || o.Side != domain.OrderSideSell || !o.RequestedQty.Equal(dec("0.1")) || o.Status != "closed" {
		t.Errorf("reopen record = %+v", o)
	}
}

// The comparison of a stored P&L is with the offer the position's deal holds
// (issue #213).
func TestSyncPnLComparesWithTheDealsOffer(t *testing.T) {
	f := newFillFixture(t)
	f.closeBoth()
	// An order counts as the open's when it was sent before the position opened.
	opened := f.at.Add(time.Minute)
	f.position.OpenedAt = &opened
	f.pnl.offers = map[string]*domain.Offer{f.position.ID: {
		Schema: domain.OfferSchemaV1,
		Arbitrage: &domain.Arbitrage{Type: domain.ArbitrageTypeFunding, Funding: &domain.FundingArbitrage{
			Long:  domain.ArbitrageLeg{ExchangeID: "bybit", Ask: dec("99")},
			Short: domain.ArbitrageLeg{ExchangeID: "okx", Bid: dec("103")},
		}},
	}}

	got := f.sync(t)

	// Long filled at 100 against an ask of 99, short at 102 against a bid of 103.
	e := got.Expected
	if e == nil || !e.Long.ExpectedPrice.Equal(dec("99")) || !e.Short.ExpectedPrice.Equal(dec("103")) {
		t.Fatalf("expected = %+v, note %q", e, got.ExpectedNote)
	}
}
