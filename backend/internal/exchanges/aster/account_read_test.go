package aster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/accounttest"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	routeAgent   = "GET fapi.asterdex.com/fapi/v3/agent"
	routeSpot    = "GET sapi.asterdex.com/api/v3/account"
	routePerp    = "GET fapi.asterdex.com/fapi/v3/balance"
	routeHistory = "POST fapi.asterdex.com/fapi/v3/aster/deposit-withdraw-history"
	routeIncomes = "GET fapi.asterdex.com/fapi/v3/income"
)

// The replies follow the venue's documentation, and the agent's the fields it is
// registered with; none was recorded.

func TestInspectKey(t *testing.T) {
	c, v, agent := privateClient(t)
	uid := strings.ToLower(mainWallet)
	v.Reply(routeAgent, 200, `[{"agentAddress":"0x1111111111111111111111111111111111111111","canPerpTrade":false,"canWithdraw":true},
		{"agentName":"gembo","agentAddress":"`+agent.Hex()+`","ipWhitelist":"","expired":1893456000000,"canSpotTrade":false,"canPerpTrade":true,"canWithdraw":false}]`)
	got, err := c.InspectKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	accounttest.Equal(t, "key", accounttest.Key(got), uid+" wallet parent= read=yes trade=yes wallets=? accounts=? withdraw=no ip=no expires=2030-01-01")

	v.Reply(routeAgent, 200, `[]`)
	if got, err = c.InspectKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	accounttest.Equal(t, "a reply that does not name the key", accounttest.Key(got), uid+" wallet parent= read=yes trade=? wallets=? accounts=? withdraw=? ip=? expires=none")

	v.Reply(routeAgent, 400, `{"code":-1000,"msg":"No agent found"}`)
	if _, err := c.InspectKey(context.Background()); err == nil {
		t.Error("a key the venue refused was read")
	}
}

func TestWallets(t *testing.T) {
	c, v, _ := privateClient(t)
	v.Reply(routeSpot, 200, `{"balances":[{"asset":"USDT","free":"4","locked":"1"}]}`)
	v.Reply(routePerp, 200, `[{"asset":"USDT","balance":"122.6","crossUnPnl":"1","maxWithdrawAmount":"23.7"}]`)
	accounttest.Equal(t, "wallets", accounttest.Wallets(c.Wallets(context.Background())), "spot: USDT=5/4\ntrading: USDT=122.6/23.7")
	v.Reply(routeSpot, 200, `{}`)
	accounttest.Equal(t, "wallets", accounttest.Wallets(c.Wallets(context.Background())), "spot: problem\ntrading: USDT=122.6/23.7")
}

func TestMovements(t *testing.T) {
	c, v, _ := privateClient(t)
	ms := time.Now().Add(-time.Hour).UnixMilli()
	old := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
	v.Reply(routeHistory, 200, fmt.Sprintf(`[{"id":"1","type":"DEPOSIT","asset":"USDT","amount":"100","state":"SUCCESS","txHash":"0x9","time":%d,"chainId":56,"accountType":"spot"},
		{"id":"2","type":"WITHDRAW","asset":"USDT","amount":"5","state":"PROCESSING","time":%d,"chainId":56,"accountType":"perp"},
		{"id":"3","type":"DEPOSIT","asset":"USDT","amount":"9","state":"SUCCESS","time":%d,"chainId":56,"accountType":"perp"}]`, ms, ms, old))
	v.Handle(routeIncomes, func(r privatetest.Request) (int, string) {
		if r.Query.Get("incomeType") != "TRANSFER" {
			return 400, `{"code":-1,"msg":"unexpected"}`
		}
		return 200, fmt.Sprintf(`[{"symbol":"","incomeType":"TRANSFER","income":"-0.375","asset":"USDT","time":%d,"tranId":"9689322392","tradeId":""},
			{"incomeType":"TRANSFER","income":"2","asset":"USDT","time":%d,"tranId":"9689322393"}]`, ms, ms)
	})
	accounttest.Equal(t, "deposits", accounttest.Read(t, c, domain.MovementDeposit, "", 5), "deposit 1 100 USDT [>spot] fee=? done chain 56")
	accounttest.Equal(t, "withdrawals", accounttest.Read(t, c, domain.MovementWithdrawal, "", 5), "withdrawal 2 5 USDT [trading>] fee=? pending chain 56")
	accounttest.Equal(t, "wallets", accounttest.Read(t, c, domain.MovementWallet, "", 5), `
		wallet 9689322392 0.375 USDT [trading>] fee=? done
		wallet 9689322393 2 USDT [>trading] fee=? done`)
	if form := params(t, v.Sent(routeHistory)[0]); form.Get("nonce") == "" || form.Get("signature") == "" || form.Get("user") == "" {
		t.Errorf("the history was asked for unsigned: %v", form)
	}
	v.Reply(routeHistory, 200, `[{"id":"1","type":"AIRDROP"}]`)
	if _, err := c.Movements(context.Background(), base.MovementQuery{Kind: domain.MovementDeposit, Until: time.Now()}); err == nil {
		t.Error("a row of an unknown type was passed over")
	}
	var un base.Unavailable
	if _, err := c.Movements(context.Background(), base.MovementQuery{Kind: domain.MovementAccount}); !errors.As(err, &un) {
		t.Errorf("transfers between accounts gave %v, want not available", err)
	}
}
