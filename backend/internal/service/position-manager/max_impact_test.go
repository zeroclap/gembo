package positionmanager

// These tests are for issue #177: with a max impact, both books are read right
// before each order that opens, an order over the limit is not sent, and no
// close is ever held back by it.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// fakeBook is one venue's order book, stamped age ago.
type fakeBook struct {
	mu         sync.Mutex
	bids, asks [][2]string // price, then size in contracts; best first
	age        time.Duration
	err        error
	reads      int
}

func (f *fakeBook) FetchOrderBook(_ context.Context, symbol string, _ int) (base.OrderBook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return base.OrderBook{}, f.err
	}
	side := func(rows [][2]string) []base.BookLevel {
		out := make([]base.BookLevel, len(rows))
		for i, r := range rows {
			out[i] = base.BookLevel{Price: dec(r[0]), Amount: dec(r[1])}
		}
		return out
	}
	now := time.Now()
	return base.OrderBook{
		Symbol: symbol, Bids: side(f.bids), Asks: side(f.asks),
		SourceTime: now.Add(-f.age), ReceivedAt: now,
	}, nil
}

func (f *fakeBook) set(bids, asks [][2]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bids, f.asks = bids, asks
}

func (f *fakeBook) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// deepBook is 0.002 % either side of 50000, deep enough for any test size.
func deepBook() *fakeBook {
	return &fakeBook{bids: [][2]string{{"49999", "1000000"}}, asks: [][2]string{{"50001", "1000000"}}}
}

// thinBook is deepBook's best prices with almost nothing at them, and the rest
// 2 % away.
func thinBook() *fakeBook {
	return &fakeBook{
		bids: [][2]string{{"49999", "0.000001"}, {"49000", "1000000"}},
		asks: [][2]string{{"50001", "0.000001"}, {"51000", "1000000"}},
	}
}

type books struct{ bybit, okx *fakeBook }

func (b books) readers() map[string]base.DepthReader {
	out := map[string]base.DepthReader{}
	if b.bybit != nil {
		out["bybit"] = b.bybit
	}
	if b.okx != nil {
		out["okx"] = b.okx
	}
	return out
}

// limited is a pending position with a max impact of limit percent, on venues
// whose books are b's. Both contracts are 1 BTC.
func limited(limit, size, portion string, steps int, b books) (*Trader, *mockPositionStore, *domain.Position, venues) {
	ps, v := newMockPositionStore(), newVenues()
	p := pendingPosition("limited", domain.SizeTypeQuantity, size, portion, steps)
	p.MaxImpactPct = dec(limit)
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, openSettings())
	tr.depthReaders = b.readers()
	return tr, ps, p, v
}

func wantPrice(t *testing.T, name string, got decimal.NullDecimal, want string) {
	t.Helper()
	if !got.Valid || !got.Decimal.Equal(dec(want)) {
		t.Errorf("%s = %v %s, want %s", name, got.Valid, got.Decimal, want)
	}
}

func TestAnOpenWithinTheMaxImpactIsSentWithItsPrediction(t *testing.T) {
	// A size of 0.02 takes 0.01 at the best and 0.01 a level further.
	b := books{
		bybit: &fakeBook{bids: [][2]string{{"49999", "1000"}}, asks: [][2]string{{"50001", "0.01"}, {"50003", "1000"}}},
		okx:   &fakeBook{bids: [][2]string{{"49999", "0.01"}, {"49997", "1000"}}, asks: [][2]string{{"50001", "1000"}}},
	}
	tr, ps, p, v := limited("0.01", "0.02", "", 0, b)

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeOpen: %v", err)
	}

	wantAmounts(t, "bybit", v.bybit.orderAmounts(), 0.02)
	wantAmounts(t, "okx", v.okx.orderAmounts(), 0.02)
	if b.bybit.readCount() != 1 || b.okx.readCount() != 1 {
		t.Errorf("reads %d and %d, want one each", b.bybit.readCount(), b.okx.readCount())
	}
	for _, o := range ps.orders {
		quoted, predicted := "50001", "50002"
		if o.Leg == "short" {
			quoted, predicted = "49999", "49998"
		}
		wantPrice(t, o.Leg+" quoted", o.QuotedPrice, quoted)
		wantPrice(t, o.Leg+" predicted", o.PredictedPrice, predicted)
	}
	got := ps.positions[p.ID]
	if got.Status != domain.PositionStatusOpen || got.StopReason != domain.StopReasonNone {
		t.Errorf("status %s, stop reason %q", got.Status, got.StopReason)
	}
	// Closing sells 0.02 to bybit's bid and buys it from okx's ask: 1 from the
	// middle of 50000.
	wantPrice(t, "long exit impact", got.LongExitImpactPct, "0.002")
	wantPrice(t, "short exit impact", got.ShortExitImpactPct, "0.002")
}

// A limit that cannot be checked refuses as one that is exceeded does, and
// nothing at all is sent: no margin setting, no order and no order record. The
// guard is in dry_run, which records whatever it is asked for, so no record also
// says that the check came first.
func TestAnOpenOverTheMaxImpactSendsNothing(t *testing.T) {
	stale := deepBook()
	stale.age = 2 * time.Minute
	broken := deepBook()
	broken.err = errors.New("the venue is down")
	empty := &fakeBook{asks: [][2]string{{"50001", "1"}}}
	short := &fakeBook{bids: [][2]string{{"49999", "0.001"}}, asks: [][2]string{{"50001", "0.001"}}}

	tests := []struct {
		name  string
		books books
		says  []string
	}{
		{"long over", books{thinBook(), deepBook()}, []string{"bybit long leg", "over the limit of 0.5%", "old"}},
		{"short over", books{deepBook(), thinBook()}, []string{"okx short leg", "over the limit"}},
		{"both over", books{thinBook(), thinBook()}, []string{"bybit long leg", "okx short leg"}},
		{"exhausted", books{deepBook(), short}, []string{"okx short leg", "hold less than 0.01"}},
		{"stale", books{stale, deepBook()}, []string{"bybit long leg", "the book cannot be used"}},
		{"unreadable", books{deepBook(), broken}, []string{"okx short leg", "the venue is down"}},
		{"one side empty", books{empty, deepBook()}, []string{"bybit long leg", "the book cannot be used"}},
		{"no reader", books{deepBook(), nil}, []string{"okx short leg", "no order book is read"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr, ps, p, v := limited("0.5", "0.01", "", 0, tt.books)
			settings := openSettings()
			settings.Mode = "dry_run"
			setGuard(tr, settings)

			err := tr.executeOpen(context.Background(), p.UserID, p.ID)

			if !errors.Is(err, errMaxImpact) {
				t.Errorf("err %v, want the max impact", err)
			}
			if got := v.received(); len(got) != 0 {
				t.Errorf("the venues received %v", got)
			}
			if len(ps.orders) != 0 {
				t.Errorf("%d order records written, want none", len(ps.orders))
			}
			got := ps.positions[p.ID]
			if got.Status != domain.PositionStatusFailed || got.StopReason != domain.StopReasonDepth {
				t.Errorf("status %s, stop reason %q", got.Status, got.StopReason)
			}
			for _, want := range append([]string{"max impact of 0.5% not met, the order was not sent"}, tt.says...) {
				if !strings.Contains(got.ErrorMessage, want) {
					t.Errorf("position says %q, which does not mention %q", got.ErrorMessage, want)
				}
			}
		})
	}
}

// A market that states no contract size cannot be walked: it is never taken as 1.
func TestAMarketWithoutAContractSizeCannotBeChecked(t *testing.T) {
	tr, ps, p, v := limited("0.5", "0.01", "", 0, books{deepBook(), deepBook()})
	ms := newMockMarketStore()
	ms.setMarket(domain.Market{ExchangeID: "bybit", Symbol: limitsSymbol, ContractSize: dec("1"), AmountStep: dec("0.001")})
	ms.setMarket(domain.Market{ExchangeID: "okx", Symbol: limitsSymbol, AmountStep: dec("0.001")})
	tr.marketStore = ms

	err := tr.executeOpen(context.Background(), p.UserID, p.ID)

	if !errors.Is(err, errMaxImpact) || !strings.Contains(err.Error(), "no contract size") {
		t.Errorf("err %v, want a refusal for the contract size", err)
	}
	if got := v.received(); len(got) != 0 || len(ps.orders) != 0 {
		t.Errorf("the venues received %v, %d records", got, len(ps.orders))
	}
}

func TestAnOpenWithoutAMaxImpactReadsNoBook(t *testing.T) {
	b := books{thinBook(), thinBook()}
	tr, ps, p, v := limited("0.5", "0.02", "0.01", 2, b)
	p.MaxImpactPct = decimal.Zero

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeOpen: %v", err)
	}

	wantAmounts(t, "bybit", v.bybit.orderAmounts(), 0.01, 0.01)
	if b.bybit.readCount()+b.okx.readCount() != 0 {
		t.Errorf("%d and %d reads, want none", b.bybit.readCount(), b.okx.readCount())
	}
	for _, o := range ps.orders {
		if o.QuotedPrice.Valid || o.PredictedPrice.Valid {
			t.Errorf("order %s has a prediction with no book read", o.ID)
		}
	}
	got := ps.positions[p.ID]
	if got.LongExitImpactPct.Valid || got.ShortExitImpactPct.Valid {
		t.Error("an exit impact with no book read")
	}
}

// The books are read again before each portion, and at the size of the portion:
// the open stops at the first one whose book has gone thin, and keeps what it
// has.
func TestASteppedOpenStopsAtThePortionWhoseBookWentThin(t *testing.T) {
	b := books{deepBook(), deepBook()}
	ps, v := newMockPositionStore(), newVenues()
	p := pendingPosition("thinned", domain.SizeTypeQuantity, "0.03", "0.01", 3)
	p.MaxImpactPct = dec("0.5")
	ps.positions[p.ID] = p
	// The okx book goes thin once the first portion is on its way.
	thin := thinBook()
	tr := newTestTrader(ps, beforeOrderExchange{v.bybit, func() error {
		b.okx.set(thin.bids, thin.asks)
		return nil
	}}, v.okx)
	tr.depthReaders = b.readers()

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeOpen: %v", err)
	}

	wantAmounts(t, "bybit", v.bybit.orderAmounts(), 0.01)
	wantAmounts(t, "okx", v.okx.orderAmounts(), 0.01)
	if len(ps.orders) != 2 {
		t.Errorf("%d order records, want the first portion's 2", len(ps.orders))
	}
	got := ps.positions[p.ID]
	if got.Status != domain.PositionStatusOpen || got.StepsCompleted != 1 || got.StopReason != domain.StopReasonDepth {
		t.Errorf("status %s, steps %d, stop reason %q", got.Status, got.StepsCompleted, got.StopReason)
	}
	for _, want := range []string{"step 2", "max impact of 0.5% not met", "okx short leg"} {
		if !strings.Contains(got.ErrorMessage, want) {
			t.Errorf("position says %q, which does not mention %q", got.ErrorMessage, want)
		}
	}
	// What the books said when the last portion that did go was sent.
	wantPrice(t, "long exit impact", got.LongExitImpactPct, "0.002")
}

func TestASteppedOpenWhoseFirstPortionIsOverSendsNoOrder(t *testing.T) {
	tr, ps, p, v := limited("0.5", "0.02", "0.01", 2, books{thinBook(), deepBook()})

	err := tr.executeOpen(context.Background(), p.UserID, p.ID)

	if !errors.Is(err, errMaxImpact) {
		t.Errorf("err %v, want the max impact", err)
	}
	// Not even the margin settings.
	if got := v.received(); len(got) != 0 {
		t.Errorf("the venues received %v", got)
	}
	got := ps.positions[p.ID]
	if got.Status != domain.PositionStatusFailed || got.StopReason != domain.StopReasonDepth || len(ps.orders) != 0 {
		t.Errorf("status %s, stop reason %q, %d records", got.Status, got.StopReason, len(ps.orders))
	}
}

// The levels hold 0.01 at the best price: a portion of 0.01 is within the limit
// where the whole 0.03 is not, and the whole is never what is walked going in.
// Going out, the display figure is of all that is then held.
func TestThePortionIsWhatIsWalked(t *testing.T) {
	book := func() *fakeBook {
		return &fakeBook{
			bids: [][2]string{{"49999", "0.01"}, {"49000", "1000"}},
			asks: [][2]string{{"50001", "0.01"}, {"51000", "1000"}},
		}
	}
	single, ps, p, v := limited("0.5", "0.03", "", 0, books{book(), book()})
	if err := single.executeOpen(context.Background(), p.UserID, p.ID); !errors.Is(err, errMaxImpact) {
		t.Fatalf("a single open of the whole: err %v, want the max impact", err)
	}
	if got := v.received(); len(got) != 0 || len(ps.orders) != 0 {
		t.Fatalf("the venues received %v", got)
	}

	b := books{book(), book()}
	stepped, ps, p, v := limited("0.5", "0.03", "0.01", 3, b)
	if err := stepped.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("a stepped open: %v", err)
	}
	wantAmounts(t, "bybit", v.bybit.orderAmounts(), 0.01, 0.01, 0.01)
	// Once before anything is sent, then once right before each portion.
	if b.bybit.readCount() != 4 || b.okx.readCount() != 4 {
		t.Errorf("reads %d and %d, want 4 each", b.bybit.readCount(), b.okx.readCount())
	}
	got := ps.positions[p.ID]
	// 0.03 sold: 0.01 at 49999 and 0.02 at 49000, from a middle of 50000.
	if !got.LongExitImpactPct.Valid || got.LongExitImpactPct.Decimal.LessThan(dec("1")) {
		t.Errorf("long exit impact %v, want that of 0.03, over 1 %%", got.LongExitImpactPct)
	}
}

// The check is on every path that opens, single and stepped, and on no other: a
// close is never held back for depth, and a size increase and
// reconciliation take no max impact.
func TestTheMaxImpactIsCheckedOnTheOpensAndOnNoOtherPath(t *testing.T) {
	for _, path := range orderPaths {
		t.Run(path.name, func(t *testing.T) {
			b := books{thinBook(), thinBook()}
			got := runPath(t, path, openSettings(), false, func(tr *Trader) {
				tr.depthReaders = b.readers()
				ps := tr.store.(*mockPositionStore)
				ps.mu.Lock()
				defer ps.mu.Unlock()
				for _, p := range ps.positions {
					p.MaxImpactPct = dec("0.5")
				}
			})
			reads := b.bybit.readCount() + b.okx.readCount()
			if path.readsBooks {
				if len(got.received) != 0 || reads == 0 {
					t.Errorf("the venues received %v after %d reads", got.received, reads)
				}
				return
			}
			if path.depthChecked {
				if len(got.received) != 0 || reads == 0 {
					t.Errorf("the venues received %v after %d reads", got.received, reads)
				}
				if path.waits {
					if got.deal.State != domain.DealStateArmed || !strings.Contains(got.said, "max impact of 0.5% not met") {
						t.Errorf("deal %s, it says %q", got.deal.State, got.said)
					}
				} else if path.arm != nil {
					if !strings.Contains(got.said, "max impact of 0.5% not met") {
						t.Errorf("the order says %q", got.said)
					}
				} else if got.position.StopReason != domain.StopReasonDepth {
					t.Errorf("stop reason %q, message %q", got.position.StopReason, got.position.ErrorMessage)
				}
				return
			}
			if len(got.received) == 0 {
				t.Errorf("nothing sent; position says %q", got.position.ErrorMessage)
			}
			if reads != 0 {
				t.Errorf("%d books read", reads)
			}
		})
	}
}

// Every path that opens a position is covered above only if it is marked.
func TestTheDepthCheckedPathsAreTheOpens(t *testing.T) {
	var got []string
	for _, path := range orderPaths {
		if path.depthChecked {
			got = append(got, path.name)
		}
	}
	if strings.Join(got, ", ") != "open, stepped open, armed entry, armed stepped entry, armed entry on an offer, "+
		"rule entry, first chunk, rule entry, later chunk" {
		t.Errorf("depth-checked paths %v", got)
	}
}
