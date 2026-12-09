package base

import (
	"errors"
	"fmt"
	"regexp"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

// refusalTypes are the CCXT error types that state the venue read the order and
// said no. Nothing else does: ExchangeError is also what an unparseable reply
// becomes, and the network types say nothing about the venue at all, so an order
// that failed with one of those may exist (issue #67).
var refusalTypes = map[ccxt.ErrorType]bool{
	"InvalidOrder":        true,
	"InsufficientFunds":   true,
	"BadSymbol":           true,
	"BadRequest":          true,
	"AuthenticationError": true,
	"PermissionDenied":    true,
	"AccountSuspended":    true,
	"AccountNotEnabled":   true,
	"OperationRejected":   true,
	"MarketClosed":        true,
	"ArgumentsRequired":   true,
}

// ccxtType returns the type of the CCXT error in err, or "".
func ccxtType(err error) (ccxt.ErrorType, string) {
	var ce *ccxt.Error
	if errors.As(err, &ce) {
		return ce.Type, ce.Message
	}
	return "", ""
}

// IsOrderNotFound reports whether err is CCXT's answer that an order does not
// exist.
func IsOrderNotFound(err error) bool {
	t, _ := ccxtType(err)
	return t == "OrderNotFound"
}

// OrderError says what a failed CreateOrder call tells about the order, by
// wrapping err with ErrDuplicateClientOrderID or ErrOrderRejected when it does,
// and leaving it as it is otherwise. duplicateCode is the code in which the
// venue says that a client order ID is in use. CCXT has no type of its own for
// it on these venues, it is an InvalidOrder or an ExchangeError, the same as
// other refusals, so only the code tells it apart.
func OrderError(prefix string, err error, duplicateCode string) error {
	t, _ := ccxtType(err)
	switch {
	case IsDuplicateClientOrderID(err, duplicateCode):
		return fmt.Errorf("%s: %w: %w", prefix, ErrDuplicateClientOrderID, err)
	case refusalTypes[t]:
		return fmt.Errorf("%s: %w: %w", prefix, ErrOrderRejected, err)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

// IsDuplicateClientOrderID reports whether err is the venue's refusal of an
// order whose client order ID is in use, by the venue's code for it.
func IsDuplicateClientOrderID(err error, code string) bool {
	t, msg := ccxtType(err)
	return t == "DuplicateOrderId" || (t != "" && code != "" && hasCode(msg, code))
}

// hasCode reports whether code stands in msg as a number of its own, not as part
// of a longer one.
func hasCode(msg, code string) bool {
	return regexp.MustCompile(`(^|[^0-9])` + regexp.QuoteMeta(code) + `([^0-9]|$)`).MatchString(msg)
}
