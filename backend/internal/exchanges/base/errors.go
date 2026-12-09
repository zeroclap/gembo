package base

import "errors"

// ErrPositionAlreadyClosed is returned by CloseMarketOrder when a reduce-only
// order is rejected because the position is already at zero on the exchange.
// Each exchange adapter detects the exchange-specific error variant and wraps
// it with this sentinel so callers can handle the condition without importing
// CCXT directly.
var ErrPositionAlreadyClosed = errors.New("position already closed on exchange")

// What a failed order call says about the order (issue #67). An error that
// wraps none of the first two leaves it open: the venue may or may not have the
// order, and only a lookup by client order ID says which.

// ErrOrderRejected is wrapped by an order call that the venue answered with a
// refusal, or that was refused before it was sent: no order exists.
var ErrOrderRejected = errors.New("order rejected, nothing was placed")

// ErrDuplicateClientOrderID is wrapped by an order call that the venue refused
// because an order with that client order ID exists already: an earlier call
// with the same ID reached it.
var ErrDuplicateClientOrderID = errors.New("an order with this client order ID exists")

// ErrOrderNotFound is returned by FetchOrderByClientID when the venue answered
// that it has no order with that client order ID.
var ErrOrderNotFound = errors.New("no order with this client order ID at the venue")

// ErrOrderUnknown is what a caller wraps when it could not tell, even by looking
// for the order, whether the venue has it. It must not roll back, retry or fail
// anything on it: the order may exist.
var ErrOrderUnknown = errors.New("the venue may have the order: its result is unknown")
