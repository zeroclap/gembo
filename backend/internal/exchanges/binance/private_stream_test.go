//go:build !race

// Not built with the race detector: CCXT's WebSocket client races on its own
// state as a connection opens and closes and as messages arrive. CI runs these
// without it.

package binance

import (
	"context"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

// positionStream starts the adapter's position stream against a local server and
// returns it with the first emission, a REST snapshot.
func positionStream(t *testing.T) (*privatetest.Stream, <-chan []base.ExchangePosition, []base.ExchangePosition) {
	t.Helper()
	c, v := privateClient(t)
	v.File("POST fapi.binance.com/fapi/v1/listenKey", "listen_key.json")
	v.File("GET fapi.binance.com/fapi/v1/leverageBracket", "leverage_bracket.json")
	v.File(routePositionRisk, "position_risk.json")
	stream := privatetest.NewStream(t, nil)
	stream.PointAt(c.api.Urls)
	c.api.HttpProxy = ""

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	emitted, err := c.Positions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if path := stream.AwaitConnection(); path != "/private/ws?listenKey=example-listen-key" {
		t.Errorf("dialled %q", path)
	}

	snapshot := stream.Next(emitted)
	if len(snapshot) != 2 {
		t.Fatalf("snapshot: got %+v", snapshot)
	}
	return stream, emitted, snapshot
}

// The first emission is a REST snapshot; each later one holds only the
// positions that changed.
func TestPrivatePositionStream(t *testing.T) {
	stream, emitted, snapshot := positionStream(t)
	if p := snapshot[0]; p.Symbol != btc || p.Side != domain.PositionSideShort || p.Contracts.String() != "0.01" ||
		p.EntryPrice.String() != "95000" || p.MarkPrice.String() != "95100" || p.LiquidationPrice.String() != "141000" ||
		p.MarginMode != "isolated" || p.MaintenanceMargin.String() != "3.804" {
		t.Errorf("snapshot BTC: got %+v", p)
	}

	changed := stream.Push(privatetest.Read(t, "ws_account_update.json"), emitted)
	if len(changed) != 1 {
		t.Fatalf("update: got %+v", changed)
	}
	if p := changed[0]; p.Symbol != btc || p.Contracts.String() != "0.004" || p.Side != domain.PositionSideShort ||
		p.EntryPrice.String() != "95000" || p.UnrealizedPnL.String() != "-2" {
		t.Errorf("update: got %+v", p)
	}

	closed := stream.Push(privatetest.Read(t, "ws_account_update_closed.json"), emitted)
	if len(closed) != 1 || closed[0].Symbol != btc || !closed[0].Contracts.IsZero() || closed[0].Side != domain.PositionSideNone {
		t.Fatalf("close: got %+v", closed)
	}
}

// No emission states the leverage, and an update has no mark price, liquidation
// price, notional or margin: they are emitted as zero, and position-manager
// stores them as zero.
func TestDefectPositionStreamUpdateDropsFields(t *testing.T) {
	stream, emitted, snapshot := positionStream(t)
	if p := snapshot[0]; !p.Leverage.IsZero() {
		t.Errorf("snapshot has leverage %s: the defect has changed, update this test", p.Leverage)
	}

	changed := stream.Push(privatetest.Read(t, "ws_account_update.json"), emitted)
	if len(changed) != 1 {
		t.Fatalf("update: got %+v", changed)
	}
	if p := changed[0]; !p.Leverage.IsZero() || !p.MarkPrice.IsZero() || !p.LiquidationPrice.IsZero() ||
		!p.Notional.IsZero() || !p.InitialMargin.IsZero() || !p.MaintenanceMargin.IsZero() {
		t.Errorf("update: got %+v; the defect has changed, update this test", p)
	}
}
