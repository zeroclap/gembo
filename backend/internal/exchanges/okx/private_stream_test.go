//go:build !race

// Not built with the race detector: CCXT's WebSocket client races on its own
// state as a connection opens and closes and as messages arrive. CI runs these
// without it.

package okx

import (
	"context"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

// positionStream starts the adapter's position stream against a local server and
// waits for it to subscribe.
func positionStream(t *testing.T) (*privatetest.Stream, <-chan []base.ExchangePosition) {
	t.Helper()
	c, _ := privateClient(t)
	stream := privatetest.NewStream(t, map[string]string{
		`"op":"login"`:     `{"event":"login","code":"0","msg":"","connId":"c"}`,
		`"op":"subscribe"`: `{"event":"subscribe","arg":{"channel":"positions","instType":"ANY"},"connId":"c"}`,
	})
	stream.PointAt(c.api.Urls)
	c.api.HttpProxy = ""

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	emitted, err := c.Positions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if path := stream.AwaitConnection(); path != "/ws/v5/private" {
		t.Errorf("dialled %q", path)
	}
	stream.AwaitMessage(`"channel":"positions"`)
	return stream, emitted
}

// OKX sends no REST snapshot. Each emission holds the positions in the frame.
func TestPrivatePositionStream(t *testing.T) {
	stream, emitted := positionStream(t)

	open := stream.Push(privatetest.Read(t, "ws_positions.json"), emitted)
	if len(open) != 1 || open[0].Symbol != btc || open[0].Side != domain.PositionSideShort ||
		open[0].Contracts.String() != "0.01" || open[0].MarginMode != "isolated" || open[0].MarkPrice.String() != "95100" {
		t.Fatalf("open: got %+v", open)
	}
	other := stream.Push(strings.ReplaceAll(privatetest.Read(t, "ws_positions.json"), "BTC-USDT-SWAP", "ETH-USDT-SWAP"), emitted)
	if len(other) != 1 || other[0].Symbol != "ETH/USDT:USDT" {
		t.Fatalf("another symbol: got %+v", other)
	}
	closed := stream.Push(privatetest.Read(t, "ws_positions_closed.json"), emitted)
	if len(closed) == 0 {
		t.Fatal("close: nothing emitted")
	}
	for _, p := range closed {
		if p.Symbol != btc || !p.Contracts.IsZero() {
			t.Errorf("close: got %+v", p)
		}
	}
}

// CCXT turns one closed net position into a long and a short, both of zero.
func TestDefectPositionStreamCloseEmitsBothSides(t *testing.T) {
	stream, emitted := positionStream(t)
	stream.Push(privatetest.Read(t, "ws_positions.json"), emitted)

	closed := stream.Push(privatetest.Read(t, "ws_positions_closed.json"), emitted)
	sides := map[domain.PositionSide]bool{}
	for _, p := range closed {
		sides[p.Side] = true
	}
	if len(closed) != 2 || !sides[domain.PositionSideLong] || !sides[domain.PositionSideShort] {
		t.Errorf("close: got %+v; the defect has changed, update this test", closed)
	}
}
