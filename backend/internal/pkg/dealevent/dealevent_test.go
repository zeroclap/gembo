package dealevent

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func position() *domain.Position {
	return &domain.Position{ID: "p", UserID: "u"}
}

// Every string of a payload and of the actor is redacted, whatever it is in.
func TestNoStringOfAnEventKeepsAURLsPathOrQuery(t *testing.T) {
	const text = `Get "https://api.example.test/v5/x?signature=SECRET1": timeout; wss://stream.example.test/ws/SECRET2`
	e := New(position(), domain.EventCloseRequested,
		domain.Actor{Kind: domain.ActorOperator, Client: "curl https://example.test/?token=SECRET3"},
		domain.CloseRequestedEvent{Reason: domain.CloseReasonNormal, Exit: &domain.ExitSnapshot{
			Unavailable: text,
			Offer:       &domain.Offer{Legacy: json.RawMessage(`{"nested":["https://example.test/a?key=SECRET4"]}`)},
		}})
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "SECRET") {
		t.Errorf("a secret is in %s", b)
	}
	if !strings.Contains(string(e.Payload), "https://api.example.test/") {
		t.Errorf("the host is gone too: %s", e.Payload)
	}
}

// The database refuses a NUL and an oversize payload, and an event must not fail
// the position write it goes with.
func TestAnEventNeverFailsItsWrite(t *testing.T) {
	long := strings.Repeat("é", 5000) + "\x00end"
	e := New(position(), domain.EventFailed, domain.Actor{Kind: domain.ActorUnknown, Client: long},
		domain.ErrorEvent{Error: long})
	var got domain.ErrorEvent
	if err := json.Unmarshal(e.Payload, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Error) > maxTextBytes || !utf8.ValidString(got.Error) || !strings.HasSuffix(got.Error, "...") {
		t.Errorf("error of %d bytes, ending %q", len(got.Error), got.Error[len(got.Error)-10:])
	}
	if len(e.Actor.Client) > domain.MaxActorClientBytes || strings.Contains(e.Actor.Client, "\x00") {
		t.Errorf("client %q", e.Actor.Client)
	}

	many := make([]string, 100)
	for i := range many {
		many[i] = strings.Repeat("x", 500)
	}
	if got := Payload(map[string]any{"list": many}); string(got) != `{"truncated":true}` {
		t.Errorf("an oversize payload is %d bytes", len(got))
	}
}

// A funding offer with a long history and loop loses those first, and the offer
// only when that is not enough.
func TestAnExitSnapshotKeepsWhatFits(t *testing.T) {
	payments := make([]domain.LoopPayment, 200)
	for i := range payments {
		payments[i] = domain.LoopPayment{ExchangeID: "bybit", Rate: decimal.NewFromInt(1)}
	}
	snapshot := func(symbol string) domain.ExitSnapshot {
		return domain.ExitSnapshot{Source: domain.ExitRedisAfterSignal, Offer: &domain.Offer{
			Version: "v1:x",
			Arbitrage: &domain.Arbitrage{Type: domain.ArbitrageTypeFunding, Symbol: symbol,
				Funding: &domain.FundingArbitrage{FullLoop: domain.FullLoopInfo{Payments: payments}}},
		}}
	}
	for _, payload := range []any{snapshot("BTC"), domain.CloseRequestedEvent{Exit: ptr(snapshot("BTC"))}} {
		got := Payload(payload)
		if len(got) > maxPayloadBytes || !strings.Contains(string(got), `"v1:x"`) || strings.Contains(string(got), `"at_hour"`) {
			t.Errorf("payload of %d bytes: %s", len(got), got)
		}
	}
	original := snapshot("BTC")
	Payload(original)
	if len(original.Offer.Arbitrage.Funding.FullLoop.Payments) != len(payments) {
		t.Error("the caller's offer was changed")
	}

	// Still too long with the detail gone: the offer goes, and it is said.
	huge := snapshot(strings.Repeat("S", 990))
	huge.Offer.Arbitrage.ExchangeA = strings.Repeat("a", 990)
	huge.Offer.Arbitrage.ExchangeB = strings.Repeat("b", 990)
	huge.Offer.Arbitrage.OfferKey = strings.Repeat("k", 990)
	huge.Offer.Arbitrage.Version = strings.Repeat("v", 990)
	huge.Offer.Version = strings.Repeat("o", 990)
	huge.Offer.Key = strings.Repeat("q", 990)
	got := Payload(huge)
	if len(got) > maxPayloadBytes || !strings.Contains(string(got), "too large") || strings.Contains(string(got), `"offer"`) {
		t.Errorf("payload of %d bytes: %s", len(got), got)
	}
}

func ptr[T any](v T) *T { return &v }
