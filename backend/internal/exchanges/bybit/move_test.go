package bybit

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
	routeInter         = "POST api.bybit.com/v5/asset/transfer/inter-transfer"
	routeUniversalSend = "POST api.bybit.com/v5/asset/transfer/universal-transfer"
	routeInterList     = "GET api.bybit.com/v5/asset/transfer/query-inter-transfer-list"

	moveID   = "0123456789abcdef0123456789abcdef"
	moveUUID = "01234567-89ab-cdef-0123-456789abcdef"
)

func walletMove() domain.InternalMove {
	return domain.InternalMove{
		Kind: domain.TransferStepWallet, Coin: "USDT", Amount: decimal.RequireFromString("10.5"),
		FromUID: "100", ToUID: "100", FromWallet: domain.WalletFunding, ToWallet: domain.WalletTrading,
		ClientID: moveID, SentAt: time.Now().Add(-time.Minute),
	}
}

func TestMove(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeInter, 200, ok(`{"transferId":"`+moveUUID+`","status":"SUCCESS"}`))
	got, err := c.Move(context.Background(), walletMove())
	if err != nil || got != (domain.MoveReceipt{VenueID: moveUUID, Status: domain.MoveDone}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	var body map[string]any
	v.Only(routeInter).JSON(t, &body)
	for name, want := range map[string]string{
		"transferId": moveUUID, "coin": "USDT", "amount": "10.5", "fromAccountType": "FUND", "toAccountType": "UNIFIED",
	} {
		if body[name] != want {
			t.Errorf("%s = %v, want %s", name, body[name], want)
		}
	}

	// Between accounts, by their UIDs as numbers.
	m := walletMove()
	m.Kind, m.FromUID, m.ToUID = domain.TransferStepAccount, "200", "100"
	v.Reply(routeUniversalSend, 200, ok(`{"transferId":"`+moveUUID+`","status":"PENDING"}`))
	got, err = c.Move(context.Background(), m)
	if err != nil || got.Status != domain.MovePending {
		t.Fatalf("got %+v, %v", got, err)
	}
	v.Only(routeUniversalSend).JSON(t, &body)
	if body["fromMemberId"] != float64(200) || body["toMemberId"] != float64(100) {
		t.Errorf("members = %v to %v", body["fromMemberId"], body["toMemberId"])
	}
}

func TestMoveFailures(t *testing.T) {
	c, v := privateClient(t)
	ctx := context.Background()
	// A code the venue states for a transfer it did not make is a refusal. One
	// about the id, or a server error, or a lost reply, says nothing.
	for name, tc := range map[string]struct {
		reply   string
		refusal bool
	}{
		"not enough":     {`{"retCode":131212,"retMsg":"insufficient balance","result":{}}`, true},
		"no permission":  {`{"retCode":10005,"retMsg":"Permission denied","result":{}}`, true},
		"the id is used": {`{"retCode":131214,"retMsg":"transferId exists","result":{}}`, false},
		"server error":   {`{"retCode":10016,"retMsg":"Server error","result":{}}`, false},
		"not a reply":    {`<html>bad gateway</html>`, false},
		"no result":      {`{"retCode":0}`, false},
	} {
		v.Reply(routeInter, 200, tc.reply)
		got, err := c.Move(ctx, walletMove())
		if name == "no result" && err == nil {
			// A reply that names no status is a move that is pending.
			if got.Status != domain.MovePending {
				t.Errorf("%s: %+v", name, got)
			}
			continue
		}
		if err == nil || base.IsRefusal(err) != tc.refusal {
			t.Errorf("%s: %+v, %v, want a refusal %v", name, got, err, tc.refusal)
		}
	}
	v.Lose(routeInter)
	if _, err := c.Move(ctx, walletMove()); err == nil || base.IsRefusal(err) {
		t.Errorf("lost: %v", err)
	}

	// What cannot be sent is not sent.
	v.Forget()
	for name, m := range map[string]func(*domain.InternalMove){
		"a bad id":      func(m *domain.InternalMove) { m.ClientID = "abc" },
		"a spot wallet": func(m *domain.InternalMove) { m.FromWallet = domain.WalletSpot },
		"a bad UID":     func(m *domain.InternalMove) { m.Kind, m.FromUID = domain.TransferStepAccount, "x" },
	} {
		move := walletMove()
		m(&move)
		if _, err := c.Move(ctx, move); !errors.Is(err, base.ErrNotSent) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if sent := v.Sent(""); len(sent) != 0 {
		t.Errorf("sent %d requests", len(sent))
	}
}

func TestFindMove(t *testing.T) {
	c, v := privateClient(t)
	ctx := context.Background()
	row := `{"transferId":"` + moveUUID + `","coin":"USDT","amount":"10.5","status":"SUCCESS"}`
	v.Reply(routeInterList, 200, ok(`{"list":[`+row+`]}`))
	got, err := c.FindMove(ctx, walletMove())
	if err != nil || got != (domain.MoveReceipt{VenueID: moveUUID, Status: domain.MoveDone}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	q := v.Only(routeInterList).Query
	if q.Get("transferId") != moveUUID || q.Get("coin") != "USDT" || q.Get("startTime") == "" || q.Get("endTime") == "" {
		t.Errorf("query = %v", q)
	}

	v.Reply(routeInterList, 200, ok(`{"list":[]}`))
	if _, err := c.FindMove(ctx, walletMove()); !errors.Is(err, base.ErrMoveNotFound) {
		t.Errorf("none: %v", err)
	}
	// One of that id which is not this move, a failed read or a reply with no
	// list is not "no such move".
	for name, reply := range map[string]string{
		"another amount": ok(`{"list":[{"transferId":"` + moveUUID + `","coin":"USDT","amount":"11","status":"SUCCESS"}]}`),
		"refused":        `{"retCode":10005,"retMsg":"Permission denied"}`,
		"no list":        ok(`{}`),
	} {
		v.Reply(routeInterList, 200, reply)
		if got, err := c.FindMove(ctx, walletMove()); err == nil || errors.Is(err, base.ErrMoveNotFound) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	// A move between accounts is read from the universal list.
	m := walletMove()
	m.Kind = domain.TransferStepAccount
	v.Reply(routeUniversal, 200, ok(`{"list":[{"transferId":"`+moveUUID+`","coin":"USDT","amount":"10.5","status":"FAILED"}]}`))
	got, err = c.FindMove(ctx, m)
	if err != nil || got.Status != domain.MoveFailed {
		t.Errorf("got %+v, %v", got, err)
	}
}
