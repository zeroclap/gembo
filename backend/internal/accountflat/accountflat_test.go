package accountflat

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

// venue is an account whose closes take effect as the test says.
type venue struct {
	id        string
	positions []base.ExchangePosition
	readErr   error
	closeErr  map[string]error // by symbol
	keeps     map[string]bool  // symbols that stay open after a close
	calls     []string
	ids       []string // client order ID of each close
	reads     int
}

func (v *venue) ID() string { return v.id }

func (v *venue) FetchPositions(context.Context) ([]base.ExchangePosition, error) {
	v.reads++
	if v.readErr != nil {
		return nil, v.readErr
	}
	return slices.Clone(v.positions), nil
}

func (v *venue) CloseMarketOrder(_ context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	v.calls = append(v.calls, string(side)+" "+symbol)
	v.ids = append(v.ids, clientOrderID)
	err := v.closeErr[symbol]
	if err != nil && !errors.Is(err, base.ErrPositionAlreadyClosed) {
		return nil, err
	}
	// A position the venue says is closed already is not there any more.
	if !v.keeps[symbol] {
		v.positions = slices.DeleteFunc(v.positions, func(p base.ExchangePosition) bool { return p.Symbol == symbol })
	}
	return &domain.ExchangeOrder{}, err
}

func pos(symbol string, side domain.PositionSide, contracts string) base.ExchangePosition {
	return base.ExchangePosition{Symbol: symbol, Side: side, Contracts: decimal.RequireFromString(contracts)}
}

var quick = Options{Settle: 50 * time.Millisecond, Poll: 5 * time.Millisecond}

func TestFlattenClosesEachPositionOnItsOwnSide(t *testing.T) {
	v := &venue{id: "bybit", positions: []base.ExchangePosition{
		pos("BTC/USDT:USDT", domain.PositionSideLong, "0.01"),
		pos("ETH/USDT:USDT", domain.PositionSideShort, "0.2"),
	}}
	res := Flatten(context.Background(), v, quick)
	if !res.Flat() || res.Found != 2 || res.Left != 0 {
		t.Fatalf("got %+v, want flat after closing 2", res)
	}
	if want := []string{"sell BTC/USDT:USDT", "buy ETH/USDT:USDT"}; !slices.Equal(v.calls, want) {
		t.Errorf("sent %v, want %v", v.calls, want)
	}
}

func TestFlattenSendsNothingToAFlatAccount(t *testing.T) {
	v := &venue{id: "okx"}
	res := Flatten(context.Background(), v, quick)
	if !res.Flat() || res.Found != 0 || len(v.calls) != 0 {
		t.Errorf("got %+v, sent %v", res, v.calls)
	}
}

// A read that failed is not an empty account.
func TestFlattenNeverReadsAFailedReadAsFlat(t *testing.T) {
	v := &venue{id: "binance", readErr: errors.New("401")}
	res := Flatten(context.Background(), v, quick)
	if res.Flat() || res.ReadErr == nil {
		t.Errorf("got %+v, want not flat with an error", res)
	}
	if len(v.calls) != 0 {
		t.Errorf("sent %v", v.calls)
	}
}

// One close that fails does not leave the others open, and is reported.
func TestFlattenGoesOnAfterAFailedClose(t *testing.T) {
	v := &venue{id: "bybit",
		positions: []base.ExchangePosition{
			pos("BTC/USDT:USDT", domain.PositionSideLong, "1"),
			pos("ETH/USDT:USDT", domain.PositionSideLong, "1"),
		},
		closeErr: map[string]error{"BTC/USDT:USDT": errors.New("rejected")},
	}
	res := Flatten(context.Background(), v, quick)
	if res.Flat() || res.CloseErr == nil || res.Left != 1 {
		t.Errorf("got %+v, want 1 left and a close error", res)
	}
	if len(v.calls) != 2 {
		t.Errorf("sent %v, want both closes tried", v.calls)
	}
}

func TestFlattenTakesAPositionClosedMeanwhileAsClosed(t *testing.T) {
	v := &venue{id: "okx",
		positions: []base.ExchangePosition{pos("BTC/USDT:USDT", domain.PositionSideShort, "1")},
		closeErr:  map[string]error{"BTC/USDT:USDT": base.ErrPositionAlreadyClosed},
	}
	res := Flatten(context.Background(), v, quick)
	if !res.Flat() || res.CloseErr != nil {
		t.Errorf("got %+v, want flat: the venue said it was closed already", res)
	}
}

// Closes that were sent but the venue still shows the position: not flat.
func TestFlattenReportsWhatIsLeft(t *testing.T) {
	v := &venue{id: "bybit",
		positions: []base.ExchangePosition{pos("BTC/USDT:USDT", domain.PositionSideLong, "1")},
		keeps:     map[string]bool{"BTC/USDT:USDT": true},
	}
	res := Flatten(context.Background(), v, quick)
	if res.Flat() || res.Left != 1 || res.CloseErr != nil || res.ReadErr != nil {
		t.Errorf("got %+v, want 1 left and no error", res)
	}
	if v.reads < 3 {
		t.Errorf("read %d times, want it read again until the time was up", v.reads)
	}
}

func TestFlattenRefusesAPositionWithNoSide(t *testing.T) {
	v := &venue{id: "bybit", positions: []base.ExchangePosition{pos("BTC/USDT:USDT", domain.PositionSideNone, "1")}}
	res := Flatten(context.Background(), v, quick)
	if res.Flat() || res.CloseErr == nil || len(v.calls) != 0 {
		t.Errorf("got %+v, sent %v", res, v.calls)
	}
}

// A close that failed because something else closed the position first is not
// why an account is not flat: the read that follows says it is.
func TestFlattenIsFlatWhenACloseFailedButTheReadIsEmpty(t *testing.T) {
	v := &venue{id: "bybit",
		positions: []base.ExchangePosition{pos("BTC/USDT:USDT", domain.PositionSideLong, "1")},
		closeErr:  map[string]error{"BTC/USDT:USDT": errors.New("reduce-only order rejected: no position")},
		keeps:     map[string]bool{},
	}
	// The venue refuses the close, and the position is gone all the same.
	v.closeErr["BTC/USDT:USDT"] = errors.New("reduce-only order rejected: no position")
	vv := &closesThenFails{venue: v}
	res := Flatten(context.Background(), vv, quick)
	if !res.Flat() || res.CloseErr == nil {
		t.Errorf("got %+v, want flat, with the failed close noted", res)
	}
}

// closesThenFails removes the position and still returns the venue's error.
type closesThenFails struct{ *venue }

func (c *closesThenFails) CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	_, err := c.venue.CloseMarketOrder(ctx, symbol, side, amount, clientOrderID)
	c.positions = nil
	return nil, errors.New("rejected: " + err.Error())
}

func TestCloseSymbolClosesOnlyThatMarket(t *testing.T) {
	v := &venue{id: "okx", positions: []base.ExchangePosition{
		pos("BTC/USDT:USDT", domain.PositionSideLong, "2"),
		pos("ETH/USDT:USDT", domain.PositionSideShort, "3"),
	}}
	if err := CloseSymbol(context.Background(), v, "ETH/USDT:USDT"); err != nil {
		t.Fatalf("got %v", err)
	}
	if len(v.calls) != 1 || !strings.Contains(v.calls[0], "ETH/USDT:USDT") {
		t.Errorf("sent %v, want one close of ETH", v.calls)
	}
}

func TestCloseSymbolFailsForAMarketItDoesNotHold(t *testing.T) {
	v := &venue{id: "okx", positions: []base.ExchangePosition{pos("BTC/USDT:USDT", domain.PositionSideLong, "2")}}
	err := CloseSymbol(context.Background(), v, "ETH/USDT:USDT")
	if err == nil || len(v.calls) != 0 {
		t.Errorf("got %v, sent %v, want an error and no order", err, v.calls)
	}
}

func TestCloseSymbolReportsAFailedClose(t *testing.T) {
	v := &venue{id: "okx",
		positions: []base.ExchangePosition{pos("BTC/USDT:USDT", domain.PositionSideLong, "2")},
		closeErr:  map[string]error{"BTC/USDT:USDT": errors.New("rejected")},
	}
	if err := CloseSymbol(context.Background(), v, "BTC/USDT:USDT"); err == nil {
		t.Error("a close the venue refused was reported as done")
	}
}

// Every order carries a client order ID that the venue takes, and a close that
// is sent again is not the same order (issue #67).
func TestEveryCloseCarriesAClientOrderIDEachVenueTakes(t *testing.T) {
	for _, id := range []string{"bybit", "binance", "okx"} {
		v := &venue{id: id, keeps: map[string]bool{"BTC/USDT:USDT": true}, positions: []base.ExchangePosition{
			pos("BTC/USDT:USDT", domain.PositionSideLong, "2"),
			pos("ETH/USDT:USDT", domain.PositionSideShort, "3"),
		}}
		// The first position stays open, so a second flatten closes it again.
		Flatten(context.Background(), v, quick)
		Flatten(context.Background(), v, quick)

		if len(v.ids) != 3 {
			t.Fatalf("%s: %d closes, want 3: %v", id, len(v.ids), v.calls)
		}
		seen := map[string]bool{}
		for _, got := range v.ids {
			if err := clientorder.Check(id, got); err != nil {
				t.Errorf("%s: %v", id, err)
			}
			if seen[got] {
				t.Errorf("%s: client order ID %s sent twice", id, got)
			}
			seen[got] = true
		}
	}
}
