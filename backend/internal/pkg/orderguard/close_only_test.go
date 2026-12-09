package orderguard_test

import (
	"context"
	"slices"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// A close-only guard (issue #74) sends a reduce-only close that names a path,
// and nothing that opens or increases exposure, though it has no state to check
// the caps against.
func TestCloseOnlyGuardSendsOnlyCloses(t *testing.T) {
	v := &venue{id: "bybit"}
	c := orderguard.Wrap(v, orderguard.NewCloseOnly(config.EnvCI))
	ctx := orderguard.WithPath(context.Background(), orderguard.PathOperator)

	if _, err := c.CloseMarketOrder(ctx, symbol, domain.OrderSideSell, 0.5, testClientID); err != nil {
		t.Fatalf("close: %v", err)
	}
	if want := []string{"close sell 0.5"}; !slices.Equal(v.calls, want) {
		t.Fatalf("sent %v, want %v", v.calls, want)
	}

	if _, err := c.CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 0.5, testClientID); err == nil {
		t.Error("an order that opens exposure was sent")
	}
	if err := c.SetMarginMode(ctx, symbol, "isolated", 2); err == nil {
		t.Error("a margin mode was set")
	}
	if len(v.calls) != 1 {
		t.Errorf("sent %v, want only the close", v.calls)
	}

	// An approval cannot be had either: it would need the kill switch and caps.
	_, err := orderguard.NewCloseOnly(config.EnvCI).Approve(ctx, orderguard.Request{
		PositionID: "p", Symbol: symbol, Leverage: 1, NewPosition: true,
		Legs: []orderguard.Leg{{Name: "long", Venue: "bybit", Side: domain.OrderSideBuy, ContractSize: d("1"), Orders: []decimal.Decimal{d("1")}}},
	})
	if r, ok := orderguard.AsRefusal(err); !ok || r.Rule != orderguard.RuleStateUnavailable {
		t.Errorf("Approve: got %v, want a state_unavailable refusal", err)
	}
}

// Without a path a close is refused, as for every guard.
func TestCloseOnlyGuardWantsAPath(t *testing.T) {
	v := &venue{id: "okx"}
	c := orderguard.Wrap(v, orderguard.NewCloseOnly(config.EnvCI))
	_, err := c.CloseMarketOrder(context.Background(), symbol, domain.OrderSideSell, 1, testClientID)
	if r, ok := orderguard.AsRefusal(err); !ok || r.Rule != orderguard.RulePathUnknown {
		t.Errorf("got %v, want a path_unknown refusal", err)
	}
	if len(v.calls) != 0 {
		t.Errorf("sent %v", v.calls)
	}
}
