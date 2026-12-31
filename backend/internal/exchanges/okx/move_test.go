package okx

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// The replies follow the venue's documentation; none was recorded.

const (
	routeTransfer = "POST www.okx.com/api/v5/asset/transfer"
	routeState    = "GET www.okx.com/api/v5/asset/transfer-state"
	routeSubs     = "GET www.okx.com/api/v5/users/subaccount/list"

	moveID = "0123456789abcdef0123456789abcdef"
)

func walletMove() domain.InternalMove {
	return domain.InternalMove{
		Kind: domain.TransferStepWallet, Coin: "USDT", Amount: decimal.RequireFromString("10.5"),
		FromWallet: domain.WalletFunding, ToWallet: domain.WalletTrading, ClientID: moveID, SentAt: time.Now(),
	}
}

func TestMove(t *testing.T) {
	c, v := privateClient(t)
	ctx := context.Background()
	v.Reply(routeTransfer, 200, `{"code":"0","msg":"","data":[{"transId":"754147","ccy":"USDT","clientId":"`+moveID+`"}]}`)
	got, err := c.Move(ctx, walletMove())
	if err != nil || got != (domain.MoveReceipt{VenueID: "754147", Status: domain.MovePending}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	var body map[string]any
	v.Only(routeTransfer).JSON(t, &body)
	for name, want := range map[string]string{"ccy": "USDT", "amt": "10.5", "from": "6", "to": "18", "type": "0", "clientId": moveID} {
		if body[name] != want {
			t.Errorf("%s = %v, want %s", name, body[name], want)
		}
	}
	if _, has := body["subAcct"]; has {
		t.Errorf("a move within an account names a sub-account: %v", body)
	}

	// Which key makes a move between accounts decides its type.
	for name, tc := range map[string]struct {
		change    func(*domain.InternalMove)
		kind, sub string
	}{
		"master to sub": {func(m *domain.InternalMove) { m.FromMaster, m.ByMaster, m.ToName = true, true, "bot1" }, "1", "bot1"},
		"sub to master, by the master": {
			func(m *domain.InternalMove) { m.ToMaster, m.ByMaster, m.FromName = true, true, "bot1" }, "2", "bot1"},
		"sub to master, by its own": {func(m *domain.InternalMove) { m.ToMaster = true }, "3", ""},
	} {
		m := walletMove()
		m.Kind = domain.TransferStepAccount
		tc.change(&m)
		v.Forget()
		if _, err := c.Move(ctx, m); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var body map[string]any
		v.Only(routeTransfer).JSON(t, &body)
		sub, _ := body["subAcct"].(string)
		if body["type"] != tc.kind || sub != tc.sub {
			t.Errorf("%s: type %v of %q", name, body["type"], sub)
		}
	}
}

func TestMoveFailures(t *testing.T) {
	c, v := privateClient(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		status  int
		reply   string
		refusal bool
	}{
		"not enough":   {200, `{"code":"58350","msg":"Insufficient balance","data":[]}`, true},
		"rate limit":   {429, `{"code":"50011","msg":"Too Many Requests","data":[]}`, true},
		"busy":         {200, `{"code":"50013","msg":"System is busy","data":[]}`, false},
		"timeout":      {200, `{"code":"50004","msg":"API endpoint request timeout","data":[]}`, false},
		"no id":        {200, `{"code":"0","msg":"","data":[]}`, false},
		"not a reply":  {502, `<html>bad gateway</html>`, false},
		"server error": {500, `{"code":"50026","msg":"System error","data":[]}`, false},
	} {
		v.Reply(routeTransfer, tc.status, tc.reply)
		got, err := c.Move(ctx, walletMove())
		if err == nil || base.IsRefusal(err) != tc.refusal {
			t.Errorf("%s: %+v, %v, want a refusal %v", name, got, err, tc.refusal)
		}
	}
	v.Lose(routeTransfer)
	if _, err := c.Move(ctx, walletMove()); err == nil || base.IsRefusal(err) {
		t.Errorf("lost: %v", err)
	}

	v.Forget()
	for name, change := range map[string]func(*domain.InternalMove){
		"a spot wallet": func(m *domain.InternalMove) { m.FromWallet = domain.WalletSpot },
		"sub to sub":    func(m *domain.InternalMove) { m.Kind = domain.TransferStepAccount },
		"a sub-account with no name": func(m *domain.InternalMove) {
			m.Kind, m.FromMaster, m.ByMaster = domain.TransferStepAccount, true, true
		},
	} {
		m := walletMove()
		change(&m)
		if _, err := c.Move(ctx, m); !errors.Is(err, base.ErrNotSent) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if sent := v.Sent(routeTransfer); len(sent) != 0 {
		t.Errorf("sent %d requests", len(sent))
	}
}

func TestFindMove(t *testing.T) {
	c, v := privateClient(t)
	ctx := context.Background()
	state := func(amount, s string) string {
		return `{"code":"0","msg":"","data":[{"transId":"754147","clientId":"` + moveID + `","ccy":"USDT","amt":"` + amount +
			`","type":"0","state":"` + s + `"}]}`
	}
	for s, want := range map[string]domain.MoveStatus{"success": domain.MoveDone, "failed": domain.MoveFailed, "pending": domain.MovePending} {
		v.Forget()
		v.Reply(routeState, 200, state("10.5", s))
		got, err := c.FindMove(ctx, walletMove())
		if err != nil || got != (domain.MoveReceipt{VenueID: "754147", Status: want}) {
			t.Errorf("%s: %+v, %v", s, got, err)
		}
		if q := v.Only(routeState).Query; q.Get("clientId") != moveID || q.Get("type") != "0" {
			t.Errorf("query = %v", q)
		}
	}
	v.Reply(routeState, 200, `{"code":"0","msg":"","data":[]}`)
	if _, err := c.FindMove(ctx, walletMove()); !errors.Is(err, base.ErrMoveNotFound) {
		t.Errorf("none: %v", err)
	}
	for name, reply := range map[string]string{
		"another amount": state("11", "success"), "refused": `{"code":"50120","msg":"no permission","data":[]}`,
	} {
		v.Reply(routeState, 200, reply)
		if got, err := c.FindMove(ctx, walletMove()); err == nil || errors.Is(err, base.ErrMoveNotFound) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

func TestSubAccount(t *testing.T) {
	c, v := privateClient(t)
	ctx := context.Background()
	v.Reply(routeSubs, 200, `{"code":"0","msg":"","data":[{"subAcct":"bot1","uid":"300"},{"subAcct":"bot2","uid":"400"}]}`)
	if name, err := c.SubAccount(ctx, "400", "bot2"); err != nil || name != "bot2" {
		t.Errorf("by name: %q, %v", name, err)
	}
	if got := v.Only(routeSubs).Query.Get("subAcct"); got != "bot2" {
		t.Errorf("subAcct = %q", got)
	}
	if name, err := c.SubAccount(ctx, "300", ""); err != nil || name != "bot1" {
		t.Errorf("by UID: %q, %v", name, err)
	}
	for _, tc := range []struct{ uid, name string }{{"999", "bot1"}, {"999", ""}, {"300", "nobody"}} {
		if name, err := c.SubAccount(ctx, tc.uid, tc.name); !errors.Is(err, base.ErrNoSubAccount) {
			t.Errorf("%+v: %q, %v", tc, name, err)
		}
	}
}
