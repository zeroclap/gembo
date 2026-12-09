package base

import (
	"errors"
	"fmt"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

func TestOrderErrorSaysOnlyWhatTheVenueSaid(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		rejected bool
		dup      bool
		code     string // the venue's duplicate code; "110072" when empty
	}{
		"invalid order":      {&ccxt.Error{Type: "InvalidOrder", Message: "min notional"}, true, false, ""},
		"insufficient funds": {&ccxt.Error{Type: "InsufficientFunds"}, true, false, ""},
		"bad symbol":         {&ccxt.Error{Type: "BadSymbol"}, true, false, ""},
		"bad request":        {&ccxt.Error{Type: "BadRequest"}, true, false, ""},
		"auth":               {&ccxt.Error{Type: "AuthenticationError"}, true, false, ""},
		"permission":         {&ccxt.Error{Type: "PermissionDenied"}, true, false, ""},
		"market closed":      {&ccxt.Error{Type: "MarketClosed"}, true, false, ""},
		"duplicate type":     {&ccxt.Error{Type: "DuplicateOrderId"}, false, true, ""},
		"duplicate code":     {&ccxt.Error{Type: "InvalidOrder", Message: `bybit {"retCode":110072,"retMsg":"OrderLinkedID is duplicate"}`}, false, true, ""},
		"duplicate code, exchange error": {
			&ccxt.Error{Type: "ExchangeError", Message: `binance {"code":-4116,"msg":"ClientOrderId is duplicated."}`}, false, true, "-4116"},
		// The types in which an order may have got through.
		"exchange error":     {&ccxt.Error{Type: "ExchangeError", Message: "could not parse the reply"}, false, false, ""},
		"network error":      {&ccxt.Error{Type: "NetworkError"}, false, false, ""},
		"request timeout":    {&ccxt.Error{Type: "RequestTimeout"}, false, false, ""},
		"exchange not avail": {&ccxt.Error{Type: "ExchangeNotAvailable"}, false, false, ""},
		"rate limit":         {&ccxt.Error{Type: "RateLimitExceeded"}, false, false, ""},
		"not a ccxt error":   {errors.New("connection reset by peer"), false, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			code := tc.code
			if code == "" {
				code = "110072"
			}
			got := OrderError("venue create order", tc.err, code)
			if tc.dup {
				// A duplicate is also what a venue calls a refusal; only the first says that
				// an order exists.
				tc.rejected = false
			}
			if errors.Is(got, ErrOrderRejected) != tc.rejected {
				t.Errorf("ErrOrderRejected is %v, want %v: %v", !tc.rejected, tc.rejected, got)
			}
			if errors.Is(got, ErrDuplicateClientOrderID) != tc.dup {
				t.Errorf("ErrDuplicateClientOrderID is %v, want %v: %v", !tc.dup, tc.dup, got)
			}
			if !errors.Is(got, tc.err) {
				t.Errorf("the cause is lost: %v", got)
			}
		})
	}
}

// The code has to stand as a number of its own: 1100721 is not 110072.
func TestDuplicateCodeIsMatchedAsAWholeNumber(t *testing.T) {
	for msg, want := range map[string]bool{
		`{"retCode":110072}`:  true,
		`code 110072`:         true,
		`110072`:              true,
		`{"retCode":1100721}`: false,
		`{"retCode":2110072}`: false,
	} {
		err := &ccxt.Error{Type: "InvalidOrder", Message: msg}
		if got := IsDuplicateClientOrderID(err, "110072"); got != want {
			t.Errorf("%q: got %v, want %v", msg, got, want)
		}
	}
	// Binance's codes are negative, and the sign belongs to the code.
	for msg, want := range map[string]bool{`{"code":-4116}`: true, `{"code":-41160}`: false, `{"code":4116}`: false} {
		if got := IsDuplicateClientOrderID(&ccxt.Error{Type: "ExchangeError", Message: msg}, "-4116"); got != want {
			t.Errorf("%q: got %v, want %v", msg, got, want)
		}
	}
	if IsDuplicateClientOrderID(&ccxt.Error{Type: "InvalidOrder", Message: "110072"}, "") {
		t.Error("an empty code matched")
	}
	if IsDuplicateClientOrderID(errors.New("110072"), "110072") {
		t.Error("an error that is not CCXT's was taken for a duplicate")
	}
}

func TestOrderErrorsSeeThroughWrapping(t *testing.T) {
	inner := &ccxt.Error{Type: "OrderNotFound", Message: "no such order"}
	wrapped := fmt.Errorf("fetch: %w", fmt.Errorf("again: %w", inner))
	if !IsOrderNotFound(wrapped) {
		t.Error("a wrapped OrderNotFound was not found")
	}
	if IsOrderNotFound(&ccxt.Error{Type: "ExchangeError"}) || IsOrderNotFound(errors.New("x")) || IsOrderNotFound(nil) {
		t.Error("something else was taken for OrderNotFound")
	}
	dup := fmt.Errorf("create: %w", &ccxt.Error{Type: "DuplicateOrderId"})
	if !IsDuplicateClientOrderID(dup, "") {
		t.Error("a wrapped DuplicateOrderId was not found")
	}
}
