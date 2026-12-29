package base

import "errors"

// ErrNotSent is a call that changes something which failed before anything was
// sent to the venue.
var ErrNotSent = errors.New("nothing was sent")

// IsRefusal says that a failed call changed nothing at the venue: the venue read
// it and said no, or it never left this process. Any other failure may have been
// carried out.
func IsRefusal(err error) bool {
	t, _ := ccxtType(err)
	return errors.Is(err, ErrNotSent) || errors.Is(err, ErrOrderRejected) || refusalTypes[t]
}
