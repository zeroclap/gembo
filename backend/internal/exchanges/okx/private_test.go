// Private paths against canned replies: the requests the adapter sends and what
// it makes of the answers, with no credentials and no network. See
// internal/exchanges/base/privatetest.

package okx

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	btc = "BTC/USDT:USDT"

	routePositions = "GET www.okx.com/api/v5/account/positions"
)

func privateClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := privatetest.New(t)
	v.Reply("GET www.okx.com/api/v5/public/instruments", 200, privatetest.Encode(t, map[string]any{
		"code": "0", "msg": "", "data": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
	}))
	v.Reply("GET www.okx.com/api/v5/asset/currencies", 200, `{"code":"0","msg":"","data":[]}`)

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithAPIKey("key"), WithSecret("secret"), WithPassphrase("passphrase"))
	v.Install(c.api)
	return c, v
}

// positionRow is one BTC-USDT-SWAP entry of the position list.
func positionRow(posSide, pos string) string {
	return `{"instType":"SWAP","instId":"BTC-USDT-SWAP","mgnMode":"cross","posSide":"` + posSide +
		`","pos":"` + pos + `","avgPx":"95000","markPx":"95100"}`
}

// positionList is OKX's reply to a position read.
func positionList(rows ...string) string {
	return `{"code":"0","msg":"","data":[` + strings.Join(rows, ",") + `]}`
}

func TestPrivateFetchPosition(t *testing.T) {
	c, v := privateClient(t)
	v.File(routePositions, "positions.json")

	pos, err := c.FetchPosition(context.Background(), btc)
	if err != nil || pos == nil {
		t.Fatalf("got %v, %v", pos, err)
	}
	if q := v.Only(routePositions).Query; q.Get("instId") != "BTC-USDT-SWAP" {
		t.Errorf("sent %v", q)
	}
	for field, got := range map[string][2]string{
		"symbol":             {pos.Symbol, btc},
		"side":               {string(pos.Side), string(domain.PositionSideShort)},
		"contracts":          {pos.Contracts.String(), "0.01"},
		"entry price":        {pos.EntryPrice.String(), "95000"},
		"mark price":         {pos.MarkPrice.String(), "95100"},
		"liquidation price":  {pos.LiquidationPrice.String(), "141000"},
		"unrealized pnl":     {pos.UnrealizedPnL.String(), "-0.01"},
		"leverage":           {pos.Leverage.String(), "2"},
		"margin mode":        {pos.MarginMode, "isolated"},
		"notional":           {pos.Notional.String(), "9.51"},
		"initial margin":     {pos.InitialMargin.String(), "4.75"},
		"maintenance margin": {pos.MaintenanceMargin.String(), "0.04"},
		"margin ratio":       {pos.MarginRatio.String(), "0.0084"},
		"collateral":         {pos.Collateral.String(), "4.74"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

// With nothing open OKX answers an empty list, or a row of zero size.
func TestPrivateNoPosition(t *testing.T) {
	c, v := privateClient(t)
	for name, body := range map[string]string{
		"empty list":      positionList(),
		"flat entry":      positionList(positionRow("net", "0")),
		"both sides flat": positionList(positionRow("long", "0"), positionRow("short", "0")),
	} {
		v.Reply(routePositions, 200, body)
		if pos, err := c.FetchPosition(context.Background(), btc); err != nil || pos != nil {
			t.Errorf("%s: got %+v, %v; want no position", name, pos, err)
		}
	}
}

// A read that failed, or one that cannot be told as a single position, must not
// pass for "no position": a caller would take the leg for flat.
func TestPrivateFetchPositionErrors(t *testing.T) {
	c, v := privateClient(t)
	for name, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"refused":    {401, `{"code":"50111","msg":"Invalid OK-ACCESS-KEY"}`, "50111"},
		"hedge mode": {200, positionList(positionRow("long", "1"), positionRow("short", "1")), "more than one open position"},
	} {
		v.Reply(routePositions, tc.status, tc.body)
		pos, err := c.FetchPosition(context.Background(), btc)
		if err == nil || pos != nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %+v, %v; want an error with %q", name, pos, err, tc.want)
		}
	}
}
