package whitebit

// The position stream against a fake of it. The messages have the shape the
// venue's documentation gives; the empty list is also what the test account's
// stream sent on 2026-12-29.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const (
	flatPush = `{"method":"positionsMargin_update","params":{"total":0,"records":[]},"id":null}`
	longPush = `{"method":"positionsMargin_update","params":{"total":2,"records":[` +
		`{"id":11,"market":"BTC_PERP","ctime":1700000000.1,"mtime":1700000000.2,"amount":"0.001","base_price":"45000","pnl":"0.25","liq_price":"23000","liq_stage":null,"margin":"22.5","position_side":"BOTH"},` +
		`{"id":13,"market":"BTC_USDT","ctime":1700000000.1,"mtime":1700000000.2,"amount":"0.002","base_price":"44000","pnl":"1","liq_price":null,"margin":"9","position_side":"BOTH"}]},"id":null}`
)

// streaming starts the position stream of a client of a fake venue and a fake
// stream.
func streaming(t *testing.T, f *fakeStream, set func(*Client)) <-chan []base.ExchangePosition {
	t.Helper()
	c, v := account(t)
	v.Reply(tokenRoute, 200, `{"websocket_token":"made-up-token"}`)
	c.wsURL = f.url()
	c.wsTiming = wsfeed.Timing{Reconnect: 10 * time.Millisecond, ReconnectMax: 20 * time.Millisecond}
	if set != nil {
		set(c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	out, err := c.Positions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		for range out {
		}
	})
	return out
}

func take(t *testing.T, out <-chan []base.ExchangePosition) []base.ExchangePosition {
	t.Helper()
	select {
	case got := <-out:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("no positions after 10 s")
		return nil
	}
}

// subscribed waits for the n-th connection to have subscribed.
func subscribed(t *testing.T, f *fakeStream, n int) *fakeDial {
	t.Helper()
	eventually(t, "a subscription", func() bool { return f.dial(n) != nil && len(f.dial(n).sent()) >= 2 })
	return f.dial(n)
}

func TestPositionStream(t *testing.T) {
	f := newFakeStream(t)
	out := streaming(t, f, nil)

	d := subscribed(t, f, 0)
	requests := d.sent()
	token, _ := json.Marshal(requests[0].Params)
	if requests[0].Method != "authorize" || string(token) != `["made-up-token","public"]` {
		t.Errorf("first request = %s %s", requests[0].Method, token)
	}
	if requests[1].Method != "positionsMargin_subscribe" || len(requests[1].Params) != 0 {
		t.Errorf("second request = %+v", requests[1])
	}

	if err := d.send(flatPush); err != nil {
		t.Fatal(err)
	}
	if got := take(t, out); got == nil || len(got) != 0 {
		t.Errorf("flat account = %+v, want an empty list", got)
	}
	if err := d.send(longPush); err != nil {
		t.Fatal(err)
	}
	got := take(t, out)
	if len(got) != 1 {
		t.Fatalf("positions = %+v, want the perpetual's alone", got)
	}
	p := got[0]
	if p.Symbol != btc || p.Side != domain.PositionSideLong || !p.Contracts.Equal(decimal.RequireFromString("0.001")) ||
		!p.EntryPrice.Equal(decimal.NewFromInt(45000)) || !p.UnrealizedPnL.Equal(decimal.RequireFromString("0.25")) ||
		!p.LiquidationPrice.Equal(decimal.NewFromInt(23000)) || p.MarginMode != "cross" {
		t.Errorf("position = %+v", p)
	}
}

// A message that is not a whole list of readable positions replaces the
// connection, and is never read as an account that holds nothing.
func TestPositionStreamReadsNoPartOfAList(t *testing.T) {
	for name, bad := range map[string]string{
		"no records":            `{"method":"positionsMargin_update","params":{"total":0},"id":null}`,
		"no total":              `{"method":"positionsMargin_update","params":{"records":[]},"id":null}`,
		"fewer than its total":  `{"method":"positionsMargin_update","params":{"total":1,"records":[]},"id":null}`,
		"a list as params":      `{"method":"positionsMargin_update","params":[],"id":null}`,
		"a row with no amount":  `{"method":"positionsMargin_update","params":{"total":1,"records":[{"market":"BTC_PERP","base_price":"1"}]},"id":null}`,
		"a frame that is broke": `{"method":`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeStream(t)
			out := streaming(t, f, nil)
			if err := subscribed(t, f, 0).send(bad); err != nil {
				t.Fatal(err)
			}
			second := subscribed(t, f, 1)
			select {
			case got := <-out:
				t.Fatalf("%+v was read out of it", got)
			default:
			}
			if err := second.send(longPush); err != nil {
				t.Fatal(err)
			}
			if got := take(t, out); len(got) != 1 {
				t.Errorf("positions = %+v", got)
			}
		})
	}
}

// A connection that stops answering is replaced, as is one whose authorization
// is refused.
func TestPositionStreamReplacesADeadConnection(t *testing.T) {
	f := newFakeStream(t)
	streaming(t, f, func(c *Client) {
		c.positionSilence = 100 * time.Millisecond
		c.bookPing = time.Hour
	})
	subscribed(t, f, 1)

	refusing := newFakeStream(t)
	refusing.answer = func(id int, _ string) string {
		return `{"error":{"code":6,"message":"require authentication"},"result":null,"id":1}`
	}
	streaming(t, refusing, nil)
	eventually(t, "a second connection", func() bool { return refusing.dial(1) != nil })
	for _, r := range refusing.dial(0).sent() {
		if r.Method == "positionsMargin_subscribe" {
			t.Error("subscribed without being authorized")
		}
	}
}
