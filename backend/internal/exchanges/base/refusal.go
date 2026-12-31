package base

import "errors"

// ErrNotSent is a call that changes something which failed before anything was
// sent to the venue.
var ErrNotSent = errors.New("nothing was sent")

// ErrRefused is a call that the venue read and said no to, by a code of its own
// that CCXT gives no telling type.
var ErrRefused = errors.New("the venue refused it")

// IsRefusal says that a failed call changed nothing at the venue: the venue read
// it and said no, or it never left this process. Any other failure may have been
// carried out.
func IsRefusal(err error) bool {
	t, _ := ccxtType(err)
	return errors.Is(err, ErrNotSent) || errors.Is(err, ErrRefused) || errors.Is(err, ErrOrderRejected) || refusalTypes[t]
}
