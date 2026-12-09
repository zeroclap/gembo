// Package accountflat finds what a test account still holds and closes it with
// nothing but the venue's own key: no database, no Redis, no position-manager
// (issue #74).
//
// It is for the cases where Gembo's own records cannot be trusted or are gone:
// a run that failed half way, a leg closed at the venue on purpose, a throwaway
// database that went with the run. The end of a private e2e run uses it to
// confirm that every account is flat, and the private-flatten command runs it
// by hand in an emergency.
//
// Every order it sends is a reduce-only close, sent through a close-only guard
// (orderguard.NewCloseOnly): the one that cannot open or increase exposure
// whatever it is asked, and has no kill switch or cap to hold a close back. It
// is the one sender of orders besides position-manager, and it sends nothing
// else.
package accountflat

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

const (
	// DefaultSettle is how long a venue is given to show an account flat after
	// the closes were sent. A market order is filled at once, but a position read
	// can lag it.
	DefaultSettle = 30 * time.Second
	// DefaultPoll is the pause between those reads.
	DefaultPoll = 2 * time.Second
)

// Venue is what flattening an account uses of a private adapter. The adapter
// from exchanges.NewPrivateExchangeFromCredential, with orderguard.NewCloseOnly
// as its guard, is one.
type Venue interface {
	ID() string
	FetchPositions(ctx context.Context) ([]base.ExchangePosition, error)
	CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error)
}

// Options tune the wait for a venue to show the account flat. Zero values take
// the defaults.
type Options struct {
	Settle time.Duration
	Poll   time.Duration
}

func (o Options) settle() time.Duration {
	if o.Settle > 0 {
		return o.Settle
	}
	return DefaultSettle
}

func (o Options) poll() time.Duration {
	if o.Poll > 0 {
		return o.Poll
	}
	return DefaultPoll
}

// Result is what happened on one account. It holds counts and an error, never an
// amount or a symbol, so that it can be printed in a log that others read.
type Result struct {
	Venue string
	// Found is how many positions the account held when it was read.
	Found int
	// Left is how many it still held at the last read. It is not known, and
	// Flat is false, when ReadErr is set.
	Left int
	// ReadErr is why the account is not known to be flat: the last read of it
	// failed, or the first one did.
	ReadErr error
	// CloseErr is the closes that failed. One that failed does not stop the
	// others from being sent, and it does not make the account not flat: a venue
	// refuses a reduce-only close of a position that something else has just
	// closed, and the read that follows says what is left.
	CloseErr error
}

// Flat reports whether the account was read as holding nothing at the end.
func (r Result) Flat() bool { return r.ReadErr == nil && r.Left == 0 }

// Open returns what the account holds. A failed read is an error, never an
// empty list.
func Open(ctx context.Context, v Venue) ([]base.ExchangePosition, error) {
	positions, err := v.FetchPositions(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s list positions: %w", v.ID(), err)
	}
	return positions, nil
}

// Flatten closes everything the account holds with reduce-only market orders,
// then reads it again until it is flat or the settle time is up. It returns what
// it found and what is left, so a caller can tell "flat" from "closes were sent".
func Flatten(ctx context.Context, v Venue, o Options) Result {
	res := Result{Venue: v.ID()}
	positions, err := Open(ctx, v)
	if err != nil {
		res.ReadErr = err
		return res
	}
	res.Found = len(positions)
	if res.Found == 0 {
		return res
	}

	closeCtx := orderguard.WithPath(ctx, orderguard.PathOperator)
	for _, p := range positions {
		if err := closeOne(closeCtx, v, p); err != nil {
			// The others are still closed: one leg held open is the worse outcome.
			res.CloseErr = errors.Join(res.CloseErr, err)
		}
	}

	deadline := time.Now().Add(o.settle())
	for {
		left, err := Open(ctx, v)
		res.ReadErr = err
		if err != nil {
			// A read that failed says nothing about the account.
			res.Left = res.Found
		} else {
			res.Left = len(left)
		}
		if err == nil && res.Left == 0 {
			return res
		}
		if ctx.Err() != nil || !time.Now().Add(o.poll()).Before(deadline) {
			return res
		}
		select {
		case <-ctx.Done():
			return res
		case <-time.After(o.poll()):
		}
	}
}

// closeOne sends the reduce-only order that closes one position.
func closeOne(ctx context.Context, v Venue, p base.ExchangePosition) error {
	var side domain.OrderSide
	switch p.Side {
	case domain.PositionSideLong:
		side = domain.OrderSideSell
	case domain.PositionSideShort:
		side = domain.OrderSideBuy
	default:
		return fmt.Errorf("%s close %s: the position states no side", v.ID(), p.Symbol)
	}
	_, err := v.CloseMarketOrder(ctx, p.Symbol, side, p.Contracts.InexactFloat64(), closeOrderID(v.ID(), p))
	switch {
	case err == nil, errors.Is(err, base.ErrPositionAlreadyClosed):
		return nil
	}
	return fmt.Errorf("%s close %s: %w", v.ID(), p.Symbol, err)
}

// closeOrderID is the client order ID of one close. An adapter sends no order
// without one (issue #67), and a venue refuses a second order with an ID it has
// seen. It is made from the moment of the call, since nothing here is stored: a
// flatten that asks again, after a close that did not take, is a new order,
// decided on what the venue then reports it holds.
func closeOrderID(venueID string, p base.ExchangePosition) string {
	return clientorder.ID("flatten:"+venueID+":"+p.Symbol, string(p.Side), "close", int(time.Now().UnixNano()))
}

// CloseSymbol closes what the account holds in one market, with the same
// reduce-only order Flatten sends, and does not wait for the venue to show it. It
// is how a test closes one leg past Gembo. A market the account holds nothing in
// is an error, not a success: the caller meant to close something.
func CloseSymbol(ctx context.Context, v Venue, symbol string) error {
	positions, err := Open(ctx, v)
	if err != nil {
		return err
	}
	closeCtx := orderguard.WithPath(ctx, orderguard.PathOperator)
	closed := 0
	var errs error
	for _, p := range positions {
		if p.Symbol != symbol {
			continue
		}
		closed++
		errs = errors.Join(errs, closeOne(closeCtx, v, p))
	}
	if errs != nil {
		return errs
	}
	if closed == 0 {
		return fmt.Errorf("%s holds nothing in %s", v.ID(), symbol)
	}
	return nil
}
