package binance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// The replies follow the venue's documentation; none was recorded.

const (
	routeAssetSend = "POST api.binance.com/sapi/v1/asset/transfer"
	routeAssetList = "GET api.binance.com/sapi/v1/asset/transfer"
	routeSubSend   = "POST api.binance.com/sapi/v1/sub-account/universalTransfer"
	routeSubMoves  = "GET api.binance.com/sapi/v1/sub-account/universalTransfer"
	routeSubList   = "GET api.binance.com/sapi/v1/sub-account/list"

	moveID = "0123456789abcdef0123456789abcdef"
)

func walletMove() domain.InternalMove {
	return domain.InternalMove{
		Kind: domain.TransferStepWallet, Coin: "USDT", Amount: decimal.RequireFromString("10.5"),
		FromWallet: domain.WalletSpot, ToWallet: domain.WalletTrading, ClientID: moveID, SentAt: time.Now().Add(-time.Minute),
	}
}

// subMove is from a sub-account's spot wallet to the master's futures wallet.
func subMove() domain.InternalMove {
	m := walletMove()
	m.Kind, m.ToMaster, m.ByMaster, m.FromName = domain.TransferStepAccount, true, true, "sub@example.test"
	return m
}

func TestMove(t *testing.T) {
	c, v := privateClient(t)
	ctx := context.Background()
	v.Reply(routeAssetSend, 200, `{"tranId":13526853623}`)
	got, err := c.Move(ctx, walletMove())
	if err != nil || got != (domain.MoveReceipt{VenueID: "13526853623", Status: domain.MovePending}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	form := v.Only(routeAssetSend).Form(t)
	if form.Get("type") != "MAIN_UMFUTURE" || form.Get("asset") != "USDT" || form.Get("amount") != "10.5" {
		t.Errorf("sent %v", form)
	}

	v.Reply(routeSubSend, 200, `{"tranId":11945860693,"clientTranId":"`+moveID+`"}`)
	got, err = c.Move(ctx, subMove())
	if err != nil || got.VenueID != "11945860693" {
		t.Fatalf("got %+v, %v", got, err)
	}
	form = v.Only(routeSubSend).Form(t)
	if form.Get("fromEmail") != "sub@example.test" || form.Has("toEmail") || form.Get("fromAccountType") != "SPOT" ||
		form.Get("toAccountType") != "USDT_FUTURE" || form.Get("clientTranId") != moveID || form.Get("asset") != "USDT" ||
		form.Get("amount") != "10.5" {
		t.Errorf("sent %v", form)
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
		"not enough":       {400, `{"code":-5013,"msg":"Asset transfer failed: insufficient balance"}`, true},
		"no permission":    {401, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`, true},
		"timeout":          {408, `{"code":-1007,"msg":"Timeout waiting for response from backend server."}`, false},
		"unexpected reply": {500, `{"code":-1006,"msg":"An unexpected response was received."}`, false},
		"no id":            {200, `{}`, false},
		"not a reply":      {502, `<html>bad gateway</html>`, false},
	} {
		v.Reply(routeAssetSend, tc.status, tc.reply)
		got, err := c.Move(ctx, walletMove())
		if err == nil || base.IsRefusal(err) != tc.refusal {
			t.Errorf("%s: %+v, %v, want a refusal %v", name, got, err, tc.refusal)
		}
	}
	v.Lose(routeAssetSend)
	if _, err := c.Move(ctx, walletMove()); err == nil || base.IsRefusal(err) {
		t.Errorf("lost: %v", err)
	}

	v.Forget()
	for name, change := range map[string]func(*domain.InternalMove){
		"an unknown pair": func(m *domain.InternalMove) { m.ToWallet = domain.WalletSpot },
		"no email":        func(m *domain.InternalMove) { m.Kind, m.ToMaster = domain.TransferStepAccount, true },
		"futures to futures": func(m *domain.InternalMove) {
			*m = subMove()
			m.FromWallet = domain.WalletTrading
		},
	} {
		m := walletMove()
		change(&m)
		if _, err := c.Move(ctx, m); !errors.Is(err, base.ErrNotSent) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if sent := v.Sent(""); len(sent) != 0 {
		t.Errorf("sent %d requests", len(sent))
	}
}

func TestFindWalletMove(t *testing.T) {
	c, v := privateClient(t)
	ctx := context.Background()
	m := walletMove()
	at := m.SentAt.Add(time.Second).UnixMilli()
	row := func(id, amount, status string) string {
		return fmt.Sprintf(`{"asset":"USDT","amount":%q,"type":"MAIN_UMFUTURE","status":%q,"tranId":%s,"timestamp":%d}`, amount, status, id, at)
	}
	list := func(rows ...string) string {
		out := ""
		for i, r := range rows {
			if i > 0 {
				out += ","
			}
			out += r
		}
		return fmt.Sprintf(`{"total":%d,"rows":[%s]}`, len(rows), out)
	}
	// With the tranId the venue gave.
	m.VenueID = "2"
	v.Reply(routeAssetList, 200, list(row("1", "10.5", "CONFIRMED"), row("2", "10.5", "CONFIRMED")))
	got, err := c.FindMove(ctx, m)
	if err != nil || got != (domain.MoveReceipt{VenueID: "2", Status: domain.MoveDone}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if q := v.Only(routeAssetList).Query; q.Get("type") != "MAIN_UMFUTURE" || q.Get("startTime") == "" || q.Get("endTime") == "" {
		t.Errorf("query = %v", q)
	}

	// Without it, the one of this coin and amount that is no other move's.
	m.VenueID, m.Known = "", []string{"1"}
	got, err = c.FindMove(ctx, m)
	if err != nil || got.VenueID != "2" {
		t.Fatalf("got %+v, %v", got, err)
	}
	m.Known = nil
	if got, err := c.FindMove(ctx, m); err == nil || errors.Is(err, base.ErrMoveNotFound) {
		t.Errorf("two that fit: %+v, %v", got, err)
	}
	v.Reply(routeAssetList, 200, list(row("1", "11", "CONFIRMED")))
	if _, err := c.FindMove(ctx, m); !errors.Is(err, base.ErrMoveNotFound) {
		t.Errorf("none that fits: %v", err)
	}
	v.Reply(routeAssetList, 200, `{"total":0}`)
	if _, err := c.FindMove(ctx, m); !errors.Is(err, base.ErrMoveNotFound) {
		t.Errorf("none at all: %v", err)
	}
	v.Reply(routeAssetList, 400, `{"code":-1021,"msg":"Timestamp for this request is outside of the recvWindow."}`)
	if _, err := c.FindMove(ctx, m); err == nil || errors.Is(err, base.ErrMoveNotFound) {
		t.Errorf("a failed read: %v", err)
	}
}

func TestFindAccountMoveAndSubAccount(t *testing.T) {
	c, v := privateClient(t)
	ctx := context.Background()
	v.Reply(routeSubMoves, 200, `{"totalCount":1,"result":[{"tranId":92275823339,"clientTranId":"`+moveID+
		`","asset":"USDT","amount":"10.5","status":"SUCCESS"}]}`)
	got, err := c.FindMove(ctx, subMove())
	if err != nil || got != (domain.MoveReceipt{VenueID: "92275823339", Status: domain.MoveDone}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if q := v.Only(routeSubMoves).Query; q.Get("clientTranId") != moveID || q.Get("fromEmail") != "sub@example.test" || q.Has("toEmail") {
		t.Errorf("query = %v", q)
	}
	v.Reply(routeSubMoves, 200, `{"totalCount":0,"result":[]}`)
	if _, err := c.FindMove(ctx, subMove()); !errors.Is(err, base.ErrMoveNotFound) {
		t.Errorf("none: %v", err)
	}

	v.Reply(routeSubList, 200, `{"subAccounts":[{"email":"Sub@example.test","isFreeze":false}]}`)
	name, err := c.SubAccount(ctx, "7", "sub@example.test")
	if err != nil || name != "Sub@example.test" {
		t.Errorf("sub-account = %q, %v", name, err)
	}
	if got := v.Only(routeSubList).Query.Get("email"); got != "sub@example.test" {
		t.Errorf("email = %q", got)
	}
	v.Reply(routeSubList, 200, `{"subAccounts":[]}`)
	if _, err := c.SubAccount(ctx, "7", "other@example.test"); !errors.Is(err, base.ErrNoSubAccount) {
		t.Errorf("not listed: %v", err)
	}
	if _, err := c.SubAccount(ctx, "7", ""); !errors.Is(err, base.ErrNoSubAccount) {
		t.Errorf("no email: %v", err)
	}
}
