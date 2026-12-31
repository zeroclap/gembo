package base

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestTextReadsStringsAndNumbers(t *testing.T) {
	for in, want := range map[string]string{`"1.50"`: "1.50", `1.5`: "1.5", `1.2e+3`: "1200", `true`: "true", `null`: "", `""`: ""} {
		var got Text
		if err := json.Unmarshal([]byte(in), &got); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", in, got, err, want)
		}
	}
	var got Text
	if err := json.Unmarshal([]byte(`{"a":1}`), &got); err == nil {
		t.Error("an object was read as a value")
	}
	if d, err := Text("").Dec(); err != nil || d.Valid {
		t.Errorf("a missing number is %v, %v; want null", d, err)
	}
	if _, err := Amount(""); !errors.Is(err, ErrUnreadableReply) {
		t.Errorf("a missing amount gave %v, want an error and never zero", err)
	}
	if _, err := Text("lots").Dec(); err == nil {
		t.Error("a word was read as a number")
	}
}

func TestAMissingListIsNotAnEmptyOne(t *testing.T) {
	type reply struct {
		Rows List[int] `json:"rows"`
	}
	for in, ok := range map[string]bool{`{"rows":[]}`: true, `{"rows":null}`: true, `{"rows":[1]}`: true, `{}`: false} {
		var r reply
		if err := json.Unmarshal([]byte(in), &r); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Rows.All(); (err == nil) != ok {
			t.Errorf("%s: %v", in, err)
		}
	}
	if _, err := DecodeReply[reply](nil, nil); err == nil {
		t.Error("an empty reply was read")
	}
}

// What is stored and shown of a failed read holds nothing the venue wrote.
func TestReadProblemHoldsNoVenueText(t *testing.T) {
	const secret = "uid 12345678 https://api.example.com/?signature=abc"
	for _, kind := range []ccxt.ErrorType{"AuthenticationError", "PermissionDenied", "RateLimitExceeded", "NetworkError", "ExchangeError"} {
		err := fmt.Errorf("read: %w", &ccxt.Error{Type: kind, Message: secret})
		if got := ReadProblem(err); got == "" || strings.Contains(got, "12345678") || strings.Contains(got, "signature") {
			t.Errorf("%s: %q", kind, got)
		}
	}
	if got := ReadProblem(fmt.Errorf("x: %w", Unavailable{Reason: "not served"})); got != "not served" {
		t.Errorf("unavailable = %q", got)
	}
	if got := ReadProblem(errors.New(secret)); strings.Contains(got, "uid") {
		t.Errorf("another error = %q", got)
	}
}

func TestReadWallet(t *testing.T) {
	failed := ReadWallet("spot", nil, errors.New("no"))
	if failed.Problem == "" || failed.ReadAt != nil || failed.Known(time.Now()) {
		t.Errorf("a wallet that was not read = %+v, want a problem and no time", failed)
	}
	w := ReadWallet("spot", []domain.WalletAmount{{Coin: "USDT", Total: decimal.NewFromInt(2)}, {Coin: "BTC"}, {Coin: "ETH", Total: decimal.NewFromInt(1)}}, nil)
	if len(w.Amounts) != 2 || w.Amounts[0].Coin != "ETH" || !w.Known(time.Now()) {
		t.Errorf("wallet = %+v, want ETH and USDT, read now", w)
	}
}

func TestPagesAndWindows(t *testing.T) {
	if err := ReadPages(context.Background(), func() (bool, error) { return false, nil }); err == nil {
		t.Error("a read that never ends was taken as whole")
	}
	since := time.Unix(1700000000, 0)
	until := since.Add(15 * 24 * time.Hour)
	at := since
	n := 0
	if err := EachWindow(since, until, 7*24*time.Hour, func(from, to time.Time) error {
		if !from.Equal(at) || to.Sub(from) > 7*24*time.Hour {
			t.Errorf("window %s to %s, want one from %s", from, to, at)
		}
		at = to
		n++
		return nil
	}); err != nil || n != 3 || !at.Equal(until) {
		t.Errorf("%d windows to %s, %v; want 3 to %s", n, at, err, until)
	}
}

func TestUniqueMovements(t *testing.T) {
	m := domain.Movement{VenueID: "1", Coin: "USDT", At: time.Now()}
	if got, err := UniqueMovements([]domain.Movement{m, m}); err != nil || len(got) != 1 {
		t.Errorf("got %d, %v; want one", len(got), err)
	}
	for name, bad := range map[string]domain.Movement{
		"id": {Coin: "USDT", At: m.At}, "coin": {VenueID: "1", At: m.At}, "time": {VenueID: "1", Coin: "USDT"},
		"sign": {VenueID: "1", Coin: "USDT", At: m.At, Amount: decimal.NewFromInt(-1)},
	} {
		if _, err := UniqueMovements([]domain.Movement{bad}); err == nil {
			t.Errorf("a movement with no usable %s was kept", name)
		}
	}
}
