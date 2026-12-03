//go:build !race

// Not built with the race detector: CCXT's WebSocket client races on its own
// state as a connection opens and closes and as messages arrive. CI runs these
// without it.

package bybit

import (
	"context"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

// positionStream subscribes to the position stream on a local server whose REST
// snapshot is the named reply file.
func positionStream(t *testing.T, snapshot string) (*privatetest.Stream, <-chan []base.ExchangePosition) {
	t.Helper()
	c, v := privateClient(t)
	v.File(routePosition, snapshot)
	stream := privatetest.NewStream(t, map[string]string{
		`"op":"auth"`:      `{"success":true,"ret_msg":"","op":"auth","conn_id":"c"}`,
		`"op":"subscribe"`: `{"success":true,"ret_msg":"","op":"subscribe","conn_id":"c"}`,
	})
	stream.PointAt(c.api.Urls)
	c.api.HttpProxy = ""

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	emitted, err := c.Positions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if path := stream.AwaitConnection(); path != "/v5/private" {
		t.Errorf("dialled %q", path)
	}
	stream.AwaitMessage(`"args":["position"]`)
	return stream, emitted
}

// The first emission is a REST snapshot; each later one holds only the
// positions that changed.
func TestPrivatePositionStream(t *testing.T) {
	stream, emitted := positionStream(t, "position_list.json")

	if snapshot := stream.Next(emitted); len(snapshot) != 1 || snapshot[0].Symbol != btc || snapshot[0].Contracts.String() != "0.01" {
		t.Fatalf("snapshot: got %+v", snapshot)
	}
	other := stream.Push(strings.ReplaceAll(privatetest.Read(t, "ws_position.json"), "BTCUSDT", "ETHUSDT"), emitted)
	if len(other) != 1 || other[0].Symbol != "ETH/USDT:USDT" {
		t.Fatalf("another symbol: got %+v", other)
	}
	changed := stream.Push(privatetest.Read(t, "ws_position.json"), emitted)
	if len(changed) != 1 || changed[0].Symbol != btc || changed[0].Contracts.String() != "0.004" ||
		changed[0].Side != domain.PositionSideShort || changed[0].EntryPrice.String() != "95000" ||
		changed[0].MarkPrice.String() != "95200" {
		t.Fatalf("update: got %+v", changed)
	}
	closed := stream.Push(privatetest.Read(t, "ws_position_closed.json"), emitted)
	if len(closed) != 1 || closed[0].Symbol != btc || !closed[0].Contracts.IsZero() || closed[0].Side != domain.PositionSideNone {
		t.Fatalf("close: got %+v", closed)
	}
}

// Since CCXT 4.5.92 the snapshot holds one position however many are open: it
// caches typed positions that its cache cannot key, so all of them collide.
// CCXT 4.5.44 emitted both.
func TestDefectPositionStreamSnapshotKeepsOne(t *testing.T) {
	stream, emitted := positionStream(t, "position_list_two.json")

	if snapshot := stream.Next(emitted); len(snapshot) != 1 || snapshot[0].Symbol != btc {
		t.Fatalf("got %+v; if both positions are there the defect is fixed, update this test", snapshot)
	}
}
