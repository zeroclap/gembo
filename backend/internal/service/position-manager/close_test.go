package positionmanager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/guardusage"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// A close that does not complete leaves the position where an operator can see
// and close it: counted by the order guard, listed by flatten, never "failed".

// flakyVenue turns down every close while err is set.
type flakyVenue struct {
	*mockTradingExchange
	err error
}

func (v *flakyVenue) CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	if v.err != nil {
		return nil, v.err
	}
	return v.mockTradingExchange.CloseMarketOrder(ctx, symbol, side, amount, clientOrderID)
}

// halfFillingVenue fills half of a close and then cancels the rest.
type halfFillingVenue struct{ *mockTradingExchange }

func (v halfFillingVenue) FetchOrder(ctx context.Context, id, symbol string) (*domain.ExchangeOrder, error) {
	o, err := v.mockTradingExchange.FetchOrder(ctx, id, symbol)
	if err != nil {
		return nil, err
	}
	o.Status, o.FilledQty = "canceled", o.FilledQty.Div(dec("2"))
	return o, nil
}

// errVenueNo is a venue that answers with a refusal: no order exists (issue #67).
var errVenueNo = fmt.Errorf("the venue says no: %w", base.ErrOrderRejected)

// closingFixture is a closing position of 0.1 a leg on two venues.
func closingFixture() (*mockPositionStore, *domain.Position, *flakyVenue, *flakyVenue) {
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusClosing)
	ps.positions[p.ID] = p
	return ps, p, &flakyVenue{mockTradingExchange: v.bybit}, &flakyVenue{mockTradingExchange: v.okx}
}

func usageOf(t *testing.T, tr *Trader, state *guardState) guardusage.Usage {
	t.Helper()
	u, err := guardusage.Current(context.Background(), state, tr.store, guardPrices{tr}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func wantHeld(t *testing.T, p *domain.Position, status domain.PositionStatus, long, short string) {
	t.Helper()
	if p.Status != status || p.CloseReason != domain.CloseReasonFailed {
		t.Errorf("status %s, close reason %q; want %s and %s", p.Status, p.CloseReason, status, domain.CloseReasonFailed)
	}
	if l, s := legBaseQty(p, "long"), legBaseQty(p, "short"); !l.Equal(dec(long)) || !s.Equal(dec(short)) {
		t.Errorf("holds long %s, short %s; want %s and %s", l, s, long, short)
	}
	if !strings.HasPrefix(p.ErrorMessage, closeFailedNote) {
		t.Errorf("message %q does not start with %q", p.ErrorMessage, closeFailedNote)
	}
}

func closeAgain(t *testing.T, tr *Trader, p *domain.Position) {
	t.Helper()
	p.Status = domain.PositionStatusClosing // as the api does for an operator
	if err := tr.executeClose(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("close again: %v", err)
	}
	if p.Status != domain.PositionStatusClosed || p.CloseReason != domain.CloseReasonNormal || p.ErrorMessage != "" {
		t.Errorf("status %s, close reason %q, message %q; want closed, normal and none", p.Status, p.CloseReason, p.ErrorMessage)
	}
}

func TestACloseThatFailsOnBothLegsKeepsThePositionOpen(t *testing.T) {
	ps, p, bybit, okx := closingFixture()
	bybit.err, okx.err = errVenueNo, errVenueNo
	tr := newTestTrader(ps, bybit, okx)
	state := setGuard(tr, openSettings())

	err := tr.executeClose(context.Background(), p.UserID, p.ID)
	if !errors.Is(err, errVenueNo) {
		t.Fatalf("error %v, want the venue's", err)
	}
	wantHeld(t, p, domain.PositionStatusOpen, "0.1", "0.1")
	if u := usageOf(t, tr, state); u.OpenPositions != 1 || len(u.VenueGrossNotional) != 2 {
		t.Errorf("usage %+v, want the position still counted on both venues", u)
	}

	bybit.err, okx.err = nil, nil
	closeAgain(t, tr, p)
}

// The leg that filled is not sent again: the venue nets a symbol, so a second
// order could take from another position.
func TestACloseThatFailsOnOneLegDoesNotSendTheOtherAgain(t *testing.T) {
	ps, p, bybit, okx := closingFixture()
	okx.err = errVenueNo
	tr := newTestTrader(ps, bybit, okx)
	state := setGuard(tr, openSettings())

	if err := tr.executeClose(context.Background(), p.UserID, p.ID); !errors.Is(err, errVenueNo) {
		t.Fatalf("error %v, want the venue's", err)
	}
	wantHeld(t, p, domain.PositionStatusPartiallyOpen, "0", "0.1")
	if !p.LongExitPrice.Equal(dec("50000")) || !p.ShortExitPrice.IsZero() {
		t.Errorf("exit prices long %s, short %s", p.LongExitPrice, p.ShortExitPrice)
	}
	if u := usageOf(t, tr, state); len(u.VenueGrossNotional) != 1 || !u.VenueGrossNotional["okx"].IsPositive() {
		t.Errorf("usage %+v, want exposure on okx only", u)
	}

	okx.err = nil
	closeAgain(t, tr, p)
	if n, m := len(bybit.createdOrders), len(okx.createdOrders); n != 1 || m != 1 {
		t.Errorf("bybit received %d orders and okx %d, want one each", n, m)
	}
	if len(state.realized) != 2 {
		t.Errorf("%d realized entries, want one per leg", len(state.realized))
	}
	if !p.LongExitPrice.Equal(dec("50000")) {
		t.Errorf("long exit price %s was lost", p.LongExitPrice)
	}
}

func TestACloseThatFillsInPartTakesOffOnlyWhatFilled(t *testing.T) {
	ps, p, bybit, okx := closingFixture()
	tr := newTestTrader(ps, halfFillingVenue{bybit.mockTradingExchange}, okx)
	state := setGuard(tr, openSettings())

	if err := tr.executeClose(context.Background(), p.UserID, p.ID); err == nil {
		t.Fatal("expected the cancellation")
	}
	wantHeld(t, p, domain.PositionStatusPartiallyOpen, "0.05", "0")
	if len(state.realized) != 2 {
		t.Errorf("%d realized entries, want the half fill and the other leg", len(state.realized))
	}
}

func TestACloseThatCannotReachAVenueSendsNeitherLeg(t *testing.T) {
	ps, p, _, okx := closingFixture()
	tr := newTestTrader(ps, okx) // no client or credential for bybit

	if err := tr.executeClose(context.Background(), p.UserID, p.ID); err == nil {
		t.Fatal("expected an error")
	}
	wantHeld(t, p, domain.PositionStatusOpen, "0.1", "0.1")
	if len(okx.createdOrders) != 0 {
		t.Errorf("okx received %v", okx.createdOrders)
	}
}

// An order for nothing is never sent: the venue is asked whether a leg recorded
// as empty is empty.
func TestNoOrderIsSentForALegRecordedAsEmpty(t *testing.T) {
	for name, tc := range map[string]struct {
		venue    *base.ExchangePosition
		fetchErr error
		other    bool   // another position holds 0.1 on the same venue
		want     string // what stops the close; "" closes the position
	}{
		"the venue holds nothing":             {},
		"what it holds is another position's": {venue: venueHolds("0.1"), other: true},
		"the venue holds something":           {venue: venueHolds("0.1"), want: "close them there"},
		"the venue cannot be asked":           {fetchErr: errVenueNo, want: errVenueNo.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			ps, p, bybit, okx := closingFixture()
			emptyOut(p, "long")
			bybit.fetchedPosition = tc.venue
			if tc.other {
				other := heldPosition(domain.PositionStatusOpen)
				other.ID = "other"
				ps.positions[other.ID] = other
			}
			long := &faultyVenue{mockTradingExchange: bybit.mockTradingExchange, fetchErr: tc.fetchErr}
			tr := newTestTrader(ps, long, okx)

			err := tr.executeClose(context.Background(), p.UserID, p.ID)

			if n, m := len(bybit.createdOrders), len(okx.createdOrders); n != 0 || m != 1 {
				t.Errorf("bybit received %d orders and okx %d, want only okx's", n, m)
			}
			if tc.want == "" {
				if err != nil || p.Status != domain.PositionStatusClosed {
					t.Errorf("error %v, status %s; want closed", err, p.Status)
				}
				return
			}
			if err == nil || !strings.Contains(p.ErrorMessage, tc.want) {
				t.Errorf("error %v, message %q; want %q", err, p.ErrorMessage, tc.want)
			}
			wantHeld(t, p, domain.PositionStatusPartiallyOpen, "0", "0")
		})
	}
}

func TestARefusalAfterAFailedCloseKeepsTheMark(t *testing.T) {
	ps, p, bybit, okx := closingFixture()
	p.CloseReason = domain.CloseReasonFailed
	tr := newTestTrader(ps, bybit, okx)
	settings := openSettings()
	settings.Mode = orderguard.ModeOff
	setGuard(tr, settings)

	if err := tr.executeClose(context.Background(), p.UserID, p.ID); err == nil {
		t.Fatal("expected a refusal")
	}
	if p.Status != domain.PositionStatusOpen || p.CloseReason != domain.CloseReasonFailed {
		t.Errorf("status %s, close reason %q; want open and still marked", p.Status, p.CloseReason)
	}
}

func TestTheSpreadMonitorDoesNotSendAFailedCloseAgain(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusOpen)
	p.ArbitrageType, p.CloseReason = domain.ArbitrageTypeSpread, domain.CloseReasonFailed
	opened := time.Now().Add(-time.Hour)
	p.OpenedAt, p.MaxHoldDuration = &opened, 1 // long past its max hold
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, openSettings())
	monitor := newSpreadMonitor(tr, tr.marketStore)

	monitor.checkPositions(context.Background())
	monitor.triggerClose(context.Background(), p, domain.CloseReasonStopLoss, domain.ExitSnapshot{})
	if got := ps.positions[p.ID]; got.Status != domain.PositionStatusOpen {
		t.Fatalf("status %s, want it left open", got.Status)
	}

	ps.positions[p.ID].CloseReason = ""
	monitor.checkPositions(context.Background())
	if got := ps.positions[p.ID]; got.Status != domain.PositionStatusClosing {
		t.Errorf("without the mark: status %s, want closing", got.Status)
	}
}

// What the spread monitor closed a position for is what the closed position says.
func TestACloseOfTheSpreadMonitorKeepsItsReason(t *testing.T) {
	for _, reason := range []domain.CloseReason{
		domain.CloseReasonTargetReached, domain.CloseReasonStopLoss, domain.CloseReasonTimeout,
	} {
		t.Run(string(reason), func(t *testing.T) {
			ps, v := newMockPositionStore(), newVenues()
			p := heldPosition(domain.PositionStatusOpen)
			p.ArbitrageType = domain.ArbitrageTypeSpread
			ps.positions[p.ID] = p
			tr, _ := guardedTrader(ps, v, openSettings())

			newSpreadMonitor(tr, tr.marketStore).triggerClose(context.Background(), p, reason, domain.ExitSnapshot{})
			if err := tr.executeClose(context.Background(), p.UserID, p.ID); err != nil {
				t.Fatal(err)
			}

			got := ps.positions[p.ID]
			if got.Status != domain.PositionStatusClosed || got.CloseReason != reason {
				t.Errorf("status %s, close reason %q; want closed and %q", got.Status, got.CloseReason, reason)
			}
		})
	}
}

func TestAGuardRefusalIsNotLoggedAsAnError(t *testing.T) {
	refusal := func(rule orderguard.Rule) error {
		return fmt.Errorf("open not sent: %w", &orderguard.Refusal{Rule: rule, Detail: "test"})
	}
	var out bytes.Buffer
	tr := newTestTrader(newMockPositionStore())
	tr.logger = slog.New(slog.NewTextHandler(&out, nil))

	for _, tc := range []struct {
		err  error
		want string
	}{
		{refusal(orderguard.RuleDryRun), "level=WARN"},
		{refusal(orderguard.RuleModeOff), "level=WARN"},
		{refusal(orderguard.RuleKillSwitch), "level=WARN"},
		{refusal(orderguard.RuleOpenPositions), "level=WARN"},
		{refusal(orderguard.RuleStateUnavailable), "level=ERROR"},
		{refusal(orderguard.RuleNotApproved), "level=ERROR"},
		{errVenueNo, "level=ERROR"},
	} {
		out.Reset()
		tr.logUnfinished(context.Background(), "execute open failed", "pos-1", tc.err)
		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("%v logged as %q, want %s", tc.err, out.String(), tc.want)
		}
	}
}
