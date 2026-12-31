package okx

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/accounttest"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	routeConfig      = "GET www.okx.com/api/v5/account/config"
	routeAssets      = "GET www.okx.com/api/v5/asset/balances"
	routeBalance     = "GET www.okx.com/api/v5/account/balance"
	routeMax         = "GET www.okx.com/api/v5/account/max-withdrawal"
	routeCurrencies  = "GET www.okx.com/api/v5/asset/currencies"
	routeAssetBills  = "GET www.okx.com/api/v5/asset/bills"
	routeDeposits    = "GET www.okx.com/api/v5/asset/deposit-history"
	routeWithdrawals = "GET www.okx.com/api/v5/asset/withdrawal-history"
	routeAddress     = "GET www.okx.com/api/v5/asset/deposit-address"
)

func list(rows ...string) string {
	return `{"code":"0","msg":"","data":[` + strings.Join(rows, ",") + `]}`
}

// The replies follow the venue's documentation; none was recorded.

func TestInspectKey(t *testing.T) {
	c, v := privateClient(t)
	for name, tc := range map[string]struct{ reply, want string }{
		// OKX has a permission to move funds that the reply is not known to name, so
		// a trading key's is not stated.
		"a sub-account's trading key": {`{"uid":"44705892343619584","mainUid":"44705892343619000","perm":"read_only,trade","ip":"192.0.2.1"}`,
			"44705892343619584 sub parent=44705892343619000 read=yes trade=yes wallets=? accounts=? withdraw=no ip=yes expires=none"},
		"a master's key that may withdraw": {`{"uid":"1","mainUid":"1","perm":"read_only,withdraw,trade","ip":""}`,
			"1 master parent= read=yes trade=yes wallets=? accounts=? withdraw=yes ip=no expires=none"},
		"a read-only key": {`{"uid":"1","mainUid":"1","perm":"read_only","ip":""}`,
			"1 master parent= read=yes trade=no wallets=no accounts=no withdraw=no ip=no expires=none"},
		"a key that may move funds": {`{"uid":"1","mainUid":"1","perm":"read_only,transfer","ip":""}`,
			"1 master parent= read=yes trade=no wallets=yes accounts=yes withdraw=no ip=no expires=none"},
	} {
		v.Reply(routeConfig, 200, list(tc.reply))
		got, err := c.InspectKey(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		accounttest.Equal(t, name, accounttest.Key(got), tc.want)
	}
	for name, reply := range map[string]string{
		"no account": list(), "no permissions": list(`{"uid":"1","mainUid":"1"}`), "refused": `{"code":"50111","msg":"Invalid OK-ACCESS-KEY","data":[]}`,
	} {
		v.Reply(routeConfig, 200, reply)
		if got, err := c.InspectKey(context.Background()); err == nil {
			t.Errorf("%s: read as %s", name, accounttest.Key(got))
		}
	}
}

func TestWallets(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeAssets, 200, list(`{"ccy":"USDT","bal":"37.5","availBal":"30","frozenBal":"7.5"}`))
	// 10 of cash, and 3 of margin with 0.5 of unrealized profit in it.
	v.Reply(routeBalance, 200, list(`{"details":[{"ccy":"USDT","cashBal":"10","eq":"13.7","upl":"0.7","isoEq":"3.5","isoUpl":"0.5"}]}`))
	v.Reply(routeMax, 200, list(`{"ccy":"USDT","maxWd":"8"}`))
	accounttest.Equal(t, "wallets", accounttest.Wallets(c.Wallets(context.Background())), "funding: USDT=37.5/30\ntrading: USDT=13/8")
	v.Reply(routeMax, 200, `{"code":"50011","msg":"Too Many Requests","data":[]}`)
	v.Reply(routeAssets, 200, `{"code":"50120","msg":"This API key doesn't have permission","data":[]}`)
	accounttest.Equal(t, "wallets", accounttest.Wallets(c.Wallets(context.Background())), "funding: problem\ntrading: USDT=13/?")
}

func TestNetworks(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeCurrencies, 200, list(`{"ccy":"USDT","chain":"USDT-TRC20","ctAddr":"gjLj6t","canDep":true,"canWd":true,"fee":"1.5","burningFeeRate":"","minWd":"2","maxWd":"1000000","minDep":"0.1","needTag":false}`,
		`{"ccy":"USDT","chain":"USDT-TON","canDep":true,"canWd":false,"minFee":"0.02","needTag":true}`))
	got, err := c.Networks(context.Background(), []string{"USDT", "USDC"})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if n := got[0]; n.Chain != "USDT-TRC20" || !n.Deposit || !n.Withdraw || n.WithdrawFee.Decimal.String() != "1.5" || n.WithdrawFeeRate.Valid || n.NeedsTag {
		t.Errorf("TRC20 = %+v", n)
	}
	if n := got[1]; n.Withdraw || n.WithdrawFee.Decimal.String() != "0.02" || !n.NeedsTag {
		t.Errorf("TON = %+v", n)
	}
	if ccy := v.Only(routeCurrencies).Query.Get("ccy"); ccy != "USDT,USDC" {
		t.Errorf("ccy = %q", ccy)
	}

	// Named none, it is every coin; a chain whose figures cannot be read is left
	// out, and does not cost the rest.
	v.Reply(routeCurrencies, 200, list(`{"ccy":"BTC","chain":"BTC-Bitcoin","fee":"0.0002"}`, `{"ccy":"ODD","chain":"ODD-Odd","fee":"free"}`))
	all, err := c.Networks(context.Background(), nil)
	if err != nil || len(all) != 1 || all[0].Coin != "BTC" {
		t.Fatalf("every coin = %+v, %v", all, err)
	}
	sent := v.Sent(routeCurrencies)
	if q := sent[len(sent)-1].Query; q.Has("ccy") {
		t.Errorf("asked for every coin with ccy = %q", q.Get("ccy"))
	}
}

func TestMovements(t *testing.T) {
	c, v := privateClient(t)
	ms := time.Now().Add(-time.Hour).UnixMilli()
	row := func(format string) string { return fmt.Sprintf(format, ms) }
	v.Reply(routeDeposits, 200, list(row(`{"depId":"d1","ccy":"USDT","chain":"USDT-TRC20","amt":"50","to":"TX","txId":"a","state":"2","ts":"%d"}`),
		row(`{"depId":"d2","ccy":"USDT","chain":"USDT-TRC20","amt":"5","state":"1","ts":"%d"}`), row(`{"depId":"d3","ccy":"USDT","chain":"USDT-TRC20","amt":"6","state":"17","ts":"%d"}`)))
	v.Reply(routeWithdrawals, 200, list(row(`{"wdId":"w1","ccy":"USDT","chain":"USDT-TRC20","amt":"7","fee":"1.5","feeCcy":"USDT","to":"TX","state":"2","ts":"%d"}`),
		row(`{"wdId":"w2","ccy":"USDT","chain":"USDT-TRC20","amt":"8","fee":"1.5","state":"-2","ts":"%d"}`), row(`{"wdId":"w3","ccy":"USDT","chain":"USDT-TRC20","amt":"9","fee":"1.5","state":"-3","ts":"%d"}`)))
	v.Handle(routeAssetBills, func(r privatetest.Request) (int, string) {
		kind := r.Query.Get("type")
		change := map[string]string{"130": "20", "131": "-21", "20": "-22", "21": "23"}[kind]
		if change == "" {
			return 200, list()
		}
		return 200, list(fmt.Sprintf(`{"billId":"b%s","ccy":"USDT","balChg":"%s","bal":"100","type":"%s","ts":"%d"}`, kind, change, kind, ms))
	})
	accounttest.Equal(t, "deposits", accounttest.Read(t, c, domain.MovementDeposit, "", 5), `
		deposit d1 50 USDT [>] fee=? done USDT-TRC20
		deposit d2 5 USDT [>] fee=? pending USDT-TRC20
		deposit d3 6 USDT [>] fee=? pending USDT-TRC20`)
	accounttest.Equal(t, "withdrawals", accounttest.Read(t, c, domain.MovementWithdrawal, "", 5), `
		withdrawal w1 7 USDT [funding>] fee=1.5 done USDT-TRC20
		withdrawal w2 8 USDT [funding>] fee=1.5 failed USDT-TRC20
		withdrawal w3 9 USDT [funding>] fee=1.5 pending USDT-TRC20`)
	// The bill says what the funding account gained or lost.
	accounttest.Equal(t, "wallets", accounttest.Read(t, c, domain.MovementWallet, "", 5), `
		wallet b130 20 USDT [trading>funding] fee=0 done
		wallet b131 21 USDT [funding>trading] fee=0 done`)
	accounttest.Equal(t, "accounts", accounttest.Read(t, c, domain.MovementAccount, "", 5), `
		account b20 22 USDT [funding>] fee=0 done
		account b21 23 USDT [>funding] fee=0 done`)
}

// OKX gives the newest rows first and cuts a page at its limit, here between two
// rows of one time.
func TestMovementsReadsEveryPage(t *testing.T) {
	c, v := privateClient(t)
	newest := time.Now().Add(-time.Hour).UnixMilli()
	const total = 230
	v.Handle(routeDeposits, func(r privatetest.Request) (int, string) {
		after, _ := strconv.ParseInt(r.Query.Get("after"), 10, 64)
		before, _ := strconv.ParseInt(r.Query.Get("before"), 10, 64)
		var rows []string
		for i := 0; i < total && len(rows) < recordPage; i++ {
			if at := newest - int64(i/2)*1000; at < after && at > before {
				rows = append(rows, fmt.Sprintf(`{"depId":"d%03d","ccy":"USDT","amt":"1","state":"2","ts":"%d"}`, i, at))
			}
		}
		return 200, list(rows...)
	})
	got := accounttest.Read(t, c, domain.MovementDeposit, "", 5)
	if n := strings.Count(got, "\n") + 1; n != total {
		t.Errorf("read %d deposits, want %d", n, total)
	}
	v.Handle(routeDeposits, func(privatetest.Request) (int, string) {
		var rows []string
		for i := range recordPage {
			rows = append(rows, fmt.Sprintf(`{"depId":"d%d","ccy":"USDT","amt":"1","state":"2","ts":"%d"}`, i, newest))
		}
		return 200, list(rows...)
	})
	if _, err := c.Movements(context.Background(), base.MovementQuery{Kind: domain.MovementDeposit, Since: time.UnixMilli(newest - 10), Until: time.Now()}); err == nil {
		t.Error("a list that cannot be paged was taken as whole")
	}
}

func TestAddresses(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeAddress, 200, list(`{"ccy":"USDT","chain":"USDT-TRC20","addr":"TX1","ctAddr":"gjLj6t","selected":true}`, `{"ccy":"USDT","chain":"USDT-TON","addr":"EQ","memo":"77"}`))
	got, err := c.Addresses(context.Background(), base.AddressQuery{Chains: map[string][]string{"USDT": nil}})
	if err != nil || len(got) != 2 || got[0].Address != "TX1" || got[1].Tag != "77" {
		t.Errorf("addresses = %+v, %v", got, err)
	}
}
