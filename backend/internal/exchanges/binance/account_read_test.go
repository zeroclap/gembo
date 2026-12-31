package binance

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/accounttest"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	routeRestrictions = "GET api.binance.com/sapi/v1/account/apiRestrictions"
	routeSpot         = "GET api.binance.com/api/v3/account"
	routeFunding      = "POST api.binance.com/sapi/v1/asset/get-funding-asset"
	routeFutures      = "GET fapi.binance.com/fapi/v3/balance"
	routeCoins        = "GET api.binance.com/sapi/v1/capital/config/getall"
	routeDeposits     = "GET api.binance.com/sapi/v1/capital/deposit/hisrec"
	routeWithdrawals  = "GET api.binance.com/sapi/v1/capital/withdraw/history"
	routeTransfers    = "GET api.binance.com/sapi/v1/asset/transfer"
	routeSubHistory   = "GET api.binance.com/sapi/v1/sub-account/transfer/subUserHistory"
	routeAddresses    = "GET api.binance.com/sapi/v1/capital/deposit/address/list"
)

// The replies follow the venue's documentation; none was recorded.

func TestInspectKey(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeSpot, 200, `{"uid":354937868,"balances":[]}`)
	v.Reply(routeRestrictions, 200, `{"ipRestrict":true,"createTime":1698645219000,"enableReading":true,"enableFutures":true,
		"enableWithdrawals":false,"enableInternalTransfer":false,"permitsUniversalTransfer":true,"tradingAuthorityExpirationTime":1893456000000}`)
	got, err := c.InspectKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	accounttest.Equal(t, "key", accounttest.Key(got),
		"354937868  parent= read=yes trade=yes wallets=yes accounts=no withdraw=no ip=yes expires=2030-01-01")

	// The right to trade spot is named: a transfer key that has it is refused.
	v.Reply(routeRestrictions, 200, `{"enableReading":true,"enableFutures":false,"enableSpotAndMarginTrading":true}`)
	if got, err = c.InspectKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Permissions, "enableSpotAndMarginTrading") {
		t.Errorf("permissions = %v", got.Permissions)
	}

	// What the venue leaves out is not stated: neither a yes nor a no.
	v.Reply(routeRestrictions, 200, `{"enableReading":true}`)
	if got, err = c.InspectKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	accounttest.Equal(t, "key", accounttest.Key(got), "354937868  parent= read=yes trade=? wallets=? accounts=? withdraw=? ip=? expires=none")

	v.Reply(routeSpot, 200, `{"balances":[]}`)
	if _, err := c.InspectKey(context.Background()); err == nil {
		t.Error("a key with no account was read")
	}
}

func TestWallets(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeSpot, 200, `{"uid":1,"balances":[{"asset":"USDT","free":"5","locked":"1"}]}`)
	v.Reply(routeFunding, 200, `[{"asset":"USDT","free":"1","locked":"2","freeze":"3","withdrawing":"4"}]`)
	v.Reply(routeFutures, 200, `[{"asset":"USDT","balance":"100.5","crossUnPnl":"3","maxWithdrawAmount":"90"},{"asset":"BNB","balance":"0.00000000","maxWithdrawAmount":"0"}]`)
	accounttest.Equal(t, "wallets", accounttest.Wallets(c.Wallets(context.Background())),
		"funding: USDT=10/1\nspot: USDT=6/5\ntrading: USDT=100.5/90")
	v.Reply(routeFunding, 400, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`)
	v.Reply(routeFutures, 200, `{"code":"200"}`)
	accounttest.Equal(t, "wallets", accounttest.Wallets(c.Wallets(context.Background())), "funding: problem\nspot: USDT=6/5\ntrading: problem")
}

func TestNetworks(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeCoins, 200, `[{"coin":"BTC","networkList":[]},{"coin":"USDT","networkList":[
		{"network":"TRX","coin":"USDT","depositEnable":true,"withdrawEnable":false,"withdrawFee":"1","withdrawMin":"10","withdrawMax":"9999999","depositDust":"0.01","contractAddress":"TR7N","withdrawTag":false}]}]`)
	got, err := c.Networks(context.Background(), []string{"USDT", "USDC"})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v; want USDT's one", got, err)
	}
	if n := got[0]; n.Coin != "USDT" || n.Chain != "TRX" || !n.Deposit || n.Withdraw || n.WithdrawFee.Decimal.String() != "1" || n.Contract != "TR7N" {
		t.Errorf("network = %+v", n)
	}

	// Named none, it is every coin; a chain whose figures cannot be read is left
	// out, and does not cost the rest.
	v.Reply(routeCoins, 200, `[{"coin":"BTC","networkList":[{"network":"BTC","withdrawFee":"0.0002"},{"network":"ODD","withdrawFee":"free"}]},
		{"coin":"USDT","networkList":[{"network":"TRX","withdrawFee":"1"}]}]`)
	all, err := c.Networks(context.Background(), nil)
	if err != nil || len(all) != 2 || all[0].Coin != "BTC" || all[0].Chain != "BTC" {
		t.Fatalf("every coin = %+v, %v", all, err)
	}
}

func TestMovements(t *testing.T) {
	c, v := privateClient(t)
	at := time.Now().Add(-time.Hour).UTC()
	ms := at.UnixMilli()
	v.Reply(routeDeposits, 200, fmt.Sprintf(`[
		{"id":"d1","amount":"50","coin":"USDT","network":"TRX","status":1,"address":"TX","txId":"0xa","insertTime":%d,"walletType":0},
		{"id":"d2","amount":"5","coin":"USDT","network":"TRX","status":6,"insertTime":%d,"walletType":1},
		{"id":"d3","amount":"6","coin":"USDT","network":"TRX","status":2,"insertTime":%d}]`, ms, ms, ms))
	v.Reply(routeWithdrawals, 200, fmt.Sprintf(`[
		{"id":"w1","amount":"8.91","transactionFee":"0.004","coin":"USDT","network":"ETH","status":6,"applyTime":"%s","walletType":1},
		{"id":"w2","amount":"1","coin":"USDT","network":"ETH","status":4,"applyTime":"%s"}]`, at.Format(time.DateTime), at.Format(time.DateTime)))
	v.Handle(routeTransfers, func(r privatetest.Request) (int, string) {
		switch r.Query.Get("type") {
		case "MAIN_UMFUTURE":
			return 200, fmt.Sprintf(`{"total":1,"rows":[{"asset":"USDT","amount":"20","type":"MAIN_UMFUTURE","status":"CONFIRMED","tranId":11415955596,"timestamp":%d}]}`, ms)
		case "UMFUTURE_FUNDING":
			return 200, fmt.Sprintf(`{"total":1,"rows":[{"asset":"USDT","amount":"3","type":"UMFUTURE_FUNDING","status":"PENDING","tranId":12,"timestamp":%d}]}`, ms)
		}
		return 200, `{"total":0}`
	})
	v.Handle(routeSubHistory, func(r privatetest.Request) (int, string) {
		if r.Query.Get("type") == "1" {
			return 200, fmt.Sprintf(`[{"counterParty":"master","type":1,"asset":"USDT","qty":"40","fromAccountType":"SPOT","toAccountType":"USDT_FUTURE","status":"SUCCESS","tranId":21,"time":%d}]`, ms)
		}
		return 200, fmt.Sprintf(`[{"counterParty":"master","type":2,"asset":"USDT","qty":"41","fromAccountType":"SPOT","toAccountType":"SPOT","status":"SUCCESS","tranId":22,"time":%d}]`, ms)
	})
	accounttest.Equal(t, "deposits", accounttest.Read(t, c, domain.MovementDeposit, "", 5), `
		deposit d1 50 USDT [>spot] fee=? done TRX
		deposit d2 5 USDT [>funding] fee=? pending TRX
		deposit d3 6 USDT [>] fee=? failed TRX`)
	accounttest.Equal(t, "withdrawals", accounttest.Read(t, c, domain.MovementWithdrawal, "", 5), `
		withdrawal w1 8.91 USDT [funding>] fee=0.004 done ETH
		withdrawal w2 1 USDT [>] fee=? pending ETH`)
	accounttest.Equal(t, "wallets", accounttest.Read(t, c, domain.MovementWallet, "", 5), `
		wallet 11415955596 20 USDT [spot>trading] fee=0 done
		wallet 12 3 USDT [trading>funding] fee=0 pending`)
	accounttest.Equal(t, "accounts", accounttest.Read(t, c, domain.MovementAccount, "", 5), `
		account 21 40 USDT [>trading] fee=0 done
		account 22 41 USDT [spot>] fee=0 done`)

	// A page that is full is followed by the next, and one direction that fails
	// fails the read.
	v.Handle(routeTransfers, func(r privatetest.Request) (int, string) {
		if r.Query.Get("type") != "MAIN_UMFUTURE" {
			return 200, `{"total":0}`
		}
		page, rows := r.Query.Get("current"), []string{}
		for i := range map[string]int{"1": transferPage, "2": 3}[page] {
			rows = append(rows, fmt.Sprintf(`{"asset":"USDT","amount":"1","status":"CONFIRMED","tranId":"%s%03d","timestamp":%d}`, page, i, ms))
		}
		return 200, fmt.Sprintf(`{"total":%d,"rows":[%s]}`, transferPage+3, strings.Join(rows, ","))
	})
	if n := strings.Count(accounttest.Read(t, c, domain.MovementWallet, "", 5), "\n") + 1; n != transferPage+3 {
		t.Errorf("read %d transfers, want %d", n, transferPage+3)
	}
	v.Handle(routeTransfers, func(r privatetest.Request) (int, string) {
		if r.Query.Get("type") == "FUNDING_MAIN" {
			return 400, `{"code":-1002,"msg":"You are not authorized to execute this request."}`
		}
		return 200, `{"total":0}`
	})
	if _, err := c.Movements(context.Background(), base.MovementQuery{Kind: domain.MovementWallet, Since: at, Until: time.Now()}); err == nil {
		t.Error("a list that lacks a direction was taken as whole")
	}
}

func TestAddresses(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeAddresses, 200, `[{"coin":"USDT","address":"TX1","tag":"","isDefault":1}]`)
	got, err := c.Addresses(context.Background(), base.AddressQuery{Chains: map[string][]string{"USDT": {"TRX"}}})
	if err != nil || len(got) != 1 || got[0].Address != "TX1" || got[0].Chain != "TRX" {
		t.Errorf("addresses = %+v, %v", got, err)
	}
	if q := v.Only(routeAddresses).Query; q.Get("network") != "TRX" || q.Get("coin") != "USDT" {
		t.Errorf("asked %v", q)
	}
}
