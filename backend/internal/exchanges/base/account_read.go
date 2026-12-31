package base

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// AccountReader reads what a key is, what its account holds and what moved in
// and out of it (issue #374). It has no way to send an order, a transfer or a
// withdrawal. Every request waits on the context's pacer.
//
// What it cannot read is an error, never an empty answer. An Unavailable error
// says that the venue does not serve it to this key.
type AccountReader interface {
	// InspectKey asks the venue whose key this is and what it may do.
	InspectKey(ctx context.Context) (domain.KeyInfo, error)
	// Wallets reads every wallet of the account. One that could not be read has a
	// Problem, no amounts and no ReadAt.
	Wallets(ctx context.Context) []domain.Wallet
	// Networks reads how the venue moves the coins in and out, and every coin it
	// moves when none is named. A chain whose figures cannot be read is left out,
	// so that one odd coin of hundreds does not take every other away.
	Networks(ctx context.Context, coins []string) ([]domain.CoinNetwork, error)
	// Movements returns every movement of a kind within a span of at most 30 days,
	// or an error: never a part of them.
	Movements(ctx context.Context, q MovementQuery) ([]domain.Movement, error)
	// Addresses returns where the account's deposits arrive. It never makes the
	// venue create an address.
	Addresses(ctx context.Context, q AddressQuery) ([]domain.DepositAddress, error)
}

// MovementQuery says which movements are wanted.
type MovementQuery struct {
	Kind         domain.MovementKind
	Since, Until time.Time
	// AccountUID is the venue's id of the account, which tells the side of a
	// transfer between accounts.
	AccountUID string
}

// AddressQuery says which deposit addresses are wanted.
type AddressQuery struct {
	// Chains are the venue's own names of the networks wanted, by coin.
	Chains map[string][]string
	// SubUID, when set, asks with a master account's key for the addresses of this
	// sub-account.
	SubUID string
}

// Unavailable is an answer that the venue does not give to this key, or at all.
// Reason is Gembo's own text, and may be shown.
type Unavailable struct{ Reason string }

func (e Unavailable) Error() string { return "not available: " + e.Reason }

// ErrUnreadableReply is a reply that lacks what is read from it.
var ErrUnreadableReply = errors.New("the reply lacks a field it should have")

// venueCode finds the number a venue gave a refusal: Bybit's retCode, or the code
// of OKX, Binance and Aster.
var venueCode = regexp.MustCompile(`(?:"(?:retCode|code)"\s*:\s*"?|\b(?:bybit|okx): code )(-?\d{1,6})\b`)

// ReadProblem is why a read failed, in words that may be stored and shown: it
// holds nothing of the venue's text, which can name the account or a URL, but the
// number of its error.
func ReadProblem(err error) string {
	problem := readProblem(err)
	var un Unavailable
	if err == nil || errors.As(err, &un) || errors.Is(err, ErrUnreadableReply) {
		return problem
	}
	if m := venueCode.FindStringSubmatch(err.Error()); m != nil && m[1] != "0" {
		problem += " (its code " + m[1] + ")"
	}
	return problem
}

func readProblem(err error) string {
	var un Unavailable
	t, _ := ccxtType(err)
	switch {
	case err == nil:
		return ""
	case errors.As(err, &un):
		return un.Reason
	case errors.Is(err, ErrUnreadableReply):
		return "the venue's reply could not be read"
	case t == "AuthenticationError", t == "AccountSuspended", t == "AccountNotEnabled":
		return "the venue did not accept the key"
	case t == "PermissionDenied":
		return "the key may not read this, or not from this address"
	case t == "RateLimitExceeded", t == "DDoSProtection":
		return "the venue's rate limit was reached"
	case t == "NetworkError", t == "RequestTimeout", t == "ExchangeNotAvailable", t == "OnMaintenance",
		errors.Is(err, context.DeadlineExceeded):
		return "the venue did not answer"
	}
	return "the venue refused the request"
}

// Text is a value a venue sends as a string or as a number.
type Text string

// UnmarshalJSON takes a string, a number, a boolean or null.
func (t *Text) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*t = Text(strings.TrimSpace(s)) // null leaves it empty
		return nil
	}
	if len(data) > 0 && (data[0] == '{' || data[0] == '[') {
		return fmt.Errorf("%w: neither a string nor a number", ErrUnreadableReply)
	}
	// A large number reached Gembo through a float64, which prints with an
	// exponent.
	if d, err := decimal.NewFromString(string(data)); err == nil {
		*t = Text(d.String())
		return nil
	}
	*t = Text(data)
	return nil
}

// Dec is the value as a number, and null when the venue sent none.
func (t Text) Dec() (decimal.NullDecimal, error) {
	if t == "" {
		return decimal.NullDecimal{}, nil
	}
	d, err := decimal.NewFromString(string(t))
	if err != nil {
		return decimal.NullDecimal{}, fmt.Errorf("%w: a number", ErrUnreadableReply)
	}
	return decimal.NewNullDecimal(d), nil
}

// Millis is the value as a time in milliseconds, and zero when there is none.
func (t Text) Millis() time.Time {
	d, err := decimal.NewFromString(string(t))
	if err != nil || !d.IsPositive() {
		return time.Time{}
	}
	return time.UnixMilli(d.IntPart()).UTC()
}

// List is a list in a reply. One that is missing is told from one that is empty.
type List[T any] struct {
	Items  []T
	Stated bool
}

// UnmarshalJSON reads a list, or null for an empty one.
func (l *List[T]) UnmarshalJSON(data []byte) error {
	l.Stated = true
	return json.Unmarshal(data, &l.Items)
}

// All returns the items, or an error when the reply had no such list.
func (l List[T]) All() ([]T, error) {
	if !l.Stated {
		return nil, fmt.Errorf("%w: a list", ErrUnreadableReply)
	}
	return l.Items, nil
}

// DecodeReply reads a raw CCXT reply into T. It takes what CCXT returned, so that
// a failed call and a reply of another shape are both errors.
func DecodeReply[T any](raw any, err error) (T, error) {
	var out T
	if err != nil {
		return out, err
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return out, fmt.Errorf("%w: %w", ErrUnreadableReply, err)
	}
	if string(data) == "null" {
		return out, fmt.Errorf("%w: it is empty", ErrUnreadableReply)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("%w: %w", ErrUnreadableReply, err)
	}
	return out, nil
}

// ReadWallet is a wallet out of what reading it gave, at now.
func ReadWallet(name string, amounts []domain.WalletAmount, err error) domain.Wallet {
	w := domain.Wallet{Name: name, Amounts: []domain.WalletAmount{}}
	if err != nil {
		w.Problem = ReadProblem(err)
		return w
	}
	for _, a := range amounts {
		if !a.Total.IsZero() || (a.Free.Valid && !a.Free.Decimal.IsZero()) {
			w.Amounts = append(w.Amounts, a)
		}
	}
	slices.SortFunc(w.Amounts, func(a, b domain.WalletAmount) int { return strings.Compare(a.Coin, b.Coin) })
	now := time.Now().UTC()
	w.ReadAt = &now
	return w
}

// Amount reads an amount that has to be there: a missing one is an error, so
// that it is never taken for zero.
func Amount(t Text) (decimal.Decimal, error) {
	d, err := t.Dec()
	if err == nil && !d.Valid {
		err = fmt.Errorf("%w: an amount", ErrUnreadableReply)
	}
	return d.Decimal, err
}

// maxReadPages bounds a paged read. One that needs more is an error, since what
// it leaves out would look like nothing.
const maxReadPages = 200

// ReadPages calls page, waiting its turn before each, until it says it is done.
func ReadPages(ctx context.Context, page func() (done bool, err error)) error {
	for range maxReadPages {
		if err := pacer.Wait(ctx); err != nil {
			return err
		}
		done, err := page()
		if err != nil || done {
			return err
		}
	}
	return errors.New("more pages than one read may take")
}

// EachWindow calls read for spans of at most width that together make since to
// until.
func EachWindow(since, until time.Time, width time.Duration, read func(from, to time.Time) error) error {
	for from := since; from.Before(until); from = from.Add(width) {
		to := from.Add(width)
		if to.After(until) {
			to = until
		}
		if err := read(from, to); err != nil {
			return err
		}
	}
	return nil
}

// UniqueMovements drops the repeats of a movement, which pages that share a
// boundary give, and refuses one that lacks its id, coin or time.
func UniqueMovements(in []domain.Movement) ([]domain.Movement, error) {
	seen := make(map[string]bool, len(in))
	out := make([]domain.Movement, 0, len(in))
	for _, m := range in {
		if m.VenueID == "" || m.Coin == "" || m.At.IsZero() || m.Amount.IsNegative() {
			return nil, fmt.Errorf("%w: a movement's id, coin, time or amount", ErrUnreadableReply)
		}
		if !seen[m.VenueID] {
			seen[m.VenueID] = true
			out = append(out, m)
		}
	}
	return out, nil
}

// Raw is v as JSON, to be stored beside what was read of it.
func Raw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// Figure is a number of a reply and where it goes.
type Figure struct {
	Of Text
	To *decimal.NullDecimal
}

// Figures reads numbers, each null when the venue sent none.
func Figures(figures ...Figure) error {
	for _, f := range figures {
		d, err := f.Of.Dec()
		if err != nil {
			return err
		}
		*f.To = d
	}
	return nil
}
