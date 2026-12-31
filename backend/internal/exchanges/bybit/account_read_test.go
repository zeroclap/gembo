package bybit

import (
	"context"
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
	routeKeyInfo   = "GET api.bybit.com/v5/user/query-api"
	routeFund      = "GET api.bybit.com/v5/asset/transfer/query-account-coins-balance"
	routeWallet    = "GET api.bybit.com/v5/account/wallet-balance"
	routeFree      = "GET api.bybit.com/v5/account/withdrawal"
	routeCoinInfo  = "GET api.bybit.com/v5/asset/coin/query-info"
	routeUniversal = "GET api.bybit.com/v5/asset/transfer/query-universal-transfer-list"
)

func ok(result string) string { return `{"retCode":0,"retMsg":"OK","result":` + result + `}` }

// The replies follow the venue's documentation; none was recorded.

func TestInspectKey(t *testing.T) {
	c, v := privateClient(t)
	for name, tc := range map[string]struct{ reply, want string }{
		"a sub-account's trading key": {
			`{"readOnly":0,"permissions":{"ContractTrade":["Order","Position"],"Wallet":["AccountTransfer","SubMemberTransferList"]},
			"ips":["192.0.2.1"],"expiredAt":"1970-01-01T00:00:00Z","userID":24617703,"isMaster":false,"parentUid":"24600000"}`,
			"24617703 sub parent=24600000 read=yes trade=yes wallets=yes accounts=yes withdraw=no ip=yes expires=none",
		},
		"a master's key that may withdraw": {
			`{"readOnly":0,"permissions":{"ContractTrade":[],"Wallet":["AccountTransfer","SubMemberTransfer","Withdraw"]},
			"ips":["*"],"expiredAt":"2030-05-15T03:21:05Z","userID":"24600000","isMaster":true,"parentUid":"0"}`,
			"24600000 master parent= read=yes trade=no wallets=yes accounts=yes withdraw=yes ip=no expires=2030-05-15",
		},
		// The permissions of a read-only key say what it may read.
		"a read-only key": {
			`{"readOnly":1,"permissions":{"ContractTrade":["Order","Position"],"Wallet":["AccountTransfer","Withdraw"]},
			"ips":[],"expiredAt":"","userID":24600000,"isMaster":true,"parentUid":"0"}`,
			"24600000 master parent= read=yes trade=no wallets=no accounts=no withdraw=no ip=no expires=none",
		},
	} {
		v.Reply(routeKeyInfo, 200, ok(tc.reply))
		got, err := c.InspectKey(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		accounttest.Equal(t, name, accounttest.Key(got), tc.want)
	}
	for name, reply := range map[string]string{
		"no account": ok(`{"readOnly":0,"permissions":{},"isMaster":true}`), "no permissions": ok(`{"readOnly":0,"userID":1,"isMaster":true}`),
		"refused": `{"retCode":10003,"retMsg":"API key is invalid."}`, "nothing": `{"retCode":0}`,
	} {
		v.Reply(routeKeyInfo, 200, reply)
		if got, err := c.InspectKey(context.Background()); err == nil {
			t.Errorf("%s: read as %s", name, accounttest.Key(got))
		}
	}
}

func TestWallets(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeFund, 200, ok(`{"accountType":"FUND","balance":[{"coin":"USDT","walletBalance":"10.5","transferBalance":"10"},{"coin":"BTC","walletBalance":"0","transferBalance":"0"}]}`))
	v.Reply(routeWallet, 200, ok(`{"list":[{"accountType":"UNIFIED","coin":[{"coin":"USDT","walletBalance":"100.25"},{"coin":"USDC","walletBalance":"3"}]}]}`))
	v.Reply(routeFree, 200, ok(`{"availableWithdrawal":"","availableWithdrawalMap":{"USDT":"80"}}`))
	accounttest.Equal(t, "wallets", accounttest.Wallets(c.Wallets(context.Background())), "funding: USDT=10.5/10\ntrading: USDC=3/? USDT=100.25/80")
	if got := v.Only(routeFund).Query.Get("accountType"); got != "FUND" {
		t.Errorf("accountType = %q", got)
	}

	// What may leave is not known: the balance still is.
	v.Reply(routeFree, 200, `{"retCode":10016,"retMsg":"Server error"}`)
	// And one wallet that cannot be read does not hide the other.
	v.Reply(routeFund, 200, `{"retCode":10005,"retMsg":"Permission denied"}`)
	accounttest.Equal(t, "wallets", accounttest.Wallets(c.Wallets(context.Background())), "funding: problem\ntrading: USDC=3/? USDT=100.25/?")

	v.Reply(routeWallet, 200, ok(`{"list":[{"coin":[{"coin":"USDT"}]}]}`))
	accounttest.Equal(t, "a balance with no amount", accounttest.Wallets(c.Wallets(context.Background())), "funding: problem\ntrading: problem")
}

func TestNetworks(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeCoinInfo, 200, ok(`{"rows":[{"coin":"USDT","chains":[
		{"chain":"TRX","chainDeposit":"1","chainWithdraw":"1","withdrawFee":"1","withdrawPercentageFee":"0","withdrawMin":"2","withdrawMax":"100000","depositMin":"0.01","contractAddress":"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"},
		{"chain":"ETH","chainDeposit":"0","chainWithdraw":"1","withdrawFee":"","withdrawPercentageFee":"","withdrawMin":"","withdrawMax":"","depositMin":"","contractAddress":""}]}]}`))
	got, err := c.Networks(context.Background(), []string{"USDT"})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if n := got[0]; !n.Deposit || !n.Withdraw || n.WithdrawFee.Decimal.String() != "1" || n.WithdrawMax.Decimal.String() != "100000" || n.Contract == "" {
		t.Errorf("TRX = %+v", n)
	}
	// No fee stated is a chain with no withdrawal, and never one that is free.
	if n := got[1]; n.Deposit || n.Withdraw || n.WithdrawFee.Valid {
		t.Errorf("ETH = %+v", n)
	}
	// Named none, it is one request for every coin; a chain whose figures cannot
	// be read is left out, and does not cost the rest.
	v.Reply(routeCoinInfo, 200, ok(`{"rows":[{"coin":"BTC","chains":[{"chain":"BTC","withdrawFee":"0.0002"},{"chain":"ODD","withdrawFee":"free"}]},
		{"coin":"USDT","chains":[{"chain":"TRX","withdrawFee":"1"}]}]}`))
	before := len(v.Sent(routeCoinInfo))
	all, err := c.Networks(context.Background(), nil)
	if err != nil || len(all) != 2 || all[0].Coin != "BTC" {
		t.Fatalf("every coin = %+v, %v", all, err)
	}
	if sent := v.Sent(routeCoinInfo)[before:]; len(sent) != 1 || sent[0].Query.Has("coin") {
		t.Errorf("asked for every coin with %d requests", len(sent))
	}
	v.Reply(routeCoinInfo, 200, ok(`{}`))
	if _, err := c.Networks(context.Background(), []string{"USDT"}); err == nil {
		t.Error("a reply with no rows was read as a coin with no networks")
	}
}

func TestMovements(t *testing.T) {
	c, v := privateClient(t)
	at := time.Now().Add(-time.Hour)
	ms, sec := at.UnixMilli(), at.Unix()
	v.Handle("GET api.bybit.com/v5/asset/deposit/query-record", func(r privatetest.Request) (int, string) {
		if r.Query.Get("cursor") == "" {
			return 200, ok(fmt.Sprintf(`{"rows":[{"id":"d1","coin":"USDT","chain":"TRX","amount":"50","txID":"0xa","status":3,"depositFee":"","successAt":"%d"}],"nextPageCursor":"next"}`, ms))
		}
		return 200, ok(fmt.Sprintf(`{"rows":[{"id":"d2","coin":"USDT","chain":"ETH","amount":"7","txID":"0xb","status":2,"successAt":"0"},
			{"id":"d3","coin":"USDT","chain":"ETH","amount":"8","txID":"0xc","status":70011,"successAt":"%d"}],"nextPageCursor":""}`, ms))
	})
	v.Reply("GET api.bybit.com/v5/asset/deposit/query-internal-record", 200, ok(fmt.Sprintf(`{"rows":[{"id":"9","type":1,"coin":"USDT","amount":"5","status":2,"createdTime":"%d"}],"nextPageCursor":""}`, sec)))
	v.Reply("GET api.bybit.com/v5/asset/withdraw/query-record", 200, ok(fmt.Sprintf(`{"rows":[
		{"coin":"USDT","chain":"TRX","amount":"77","withdrawFee":"1","withdrawId":"w1","status":"success","createTime":"%d"},
		{"coin":"USDT","chain":"TRX","amount":"5","withdrawFee":"1","withdrawId":"w2","status":"MoreInformationRequired","createTime":"%d"}],"nextPageCursor":""}`, ms, ms)))
	v.Reply("GET api.bybit.com/v5/asset/transfer/query-inter-transfer-list", 200, ok(fmt.Sprintf(`{"list":[{"transferId":"t1","coin":"USDT","amount":"20","fromAccountType":"FUND","toAccountType":"UNIFIED","timestamp":"%d","status":"SUCCESS"}],"nextPageCursor":""}`, ms)))
	v.Reply(routeUniversal, 200, ok(fmt.Sprintf(`{"list":[
		{"transferId":"u1","coin":"USDT","amount":"30","fromMemberId":"1","toMemberId":"2","fromAccountType":"FUND","toAccountType":"UNIFIED","timestamp":"%d","status":"SUCCESS"},
		{"transferId":"u2","coin":"USDT","amount":"31","fromMemberId":"2","toMemberId":"1","fromAccountType":"UNIFIED","toAccountType":"FUND","timestamp":"%d","status":"FAILED"},
		{"transferId":"u3","coin":"USDT","amount":"32","fromMemberId":"3","toMemberId":"1","fromAccountType":"FUND","toAccountType":"FUND","timestamp":"%d","status":"SUCCESS"}],"nextPageCursor":""}`, ms, ms, ms)))

	accounttest.Equal(t, "deposits", accounttest.Read(t, c, domain.MovementDeposit, "2", 5), `
		deposit d1 50 USDT [>] fee=? done TRX
		deposit d2 7 USDT [>] fee=? pending ETH
		deposit d3 8 USDT [>] fee=? failed ETH
		deposit internal:9 5 USDT [>] fee=? done internal`)
	accounttest.Equal(t, "withdrawals", accounttest.Read(t, c, domain.MovementWithdrawal, "2", 5), `
		withdrawal w1 77 USDT [>] fee=1 done TRX
		withdrawal w2 5 USDT [>] fee=1 pending TRX`)
	accounttest.Equal(t, "wallets", accounttest.Read(t, c, domain.MovementWallet, "2", 20), `wallet t1 20 USDT [funding>trading] fee=0 done`)
	if n := len(v.Sent("GET api.bybit.com/v5/asset/transfer/query-inter-transfer-list")); n != 3 {
		t.Errorf("20 days of transfers took %d requests, want 3 of 7 days", n)
	}
	// Only what the account is a side of.
	accounttest.Equal(t, "accounts", accounttest.Read(t, c, domain.MovementAccount, "2", 5), `
		account u1 30 USDT [>trading] fee=0 done
		account u2 31 USDT [trading>] fee=0 failed`)

	if _, err := c.Movements(context.Background(), base.MovementQuery{Kind: domain.MovementAccount, Since: at, Until: time.Now()}); err == nil {
		t.Error("transfers between accounts were read with no account to read them for")
	}
	v.Reply(routeUniversal, 200, `{"retCode":10005,"retMsg":"Permission denied, please check your API key permissions."}`)
	_, err := c.Movements(context.Background(), base.MovementQuery{Kind: domain.MovementAccount, Since: at, Until: time.Now(), AccountUID: "2"})
	if err == nil || !strings.Contains(base.ReadProblem(err), "may not read") {
		t.Errorf("a refused read gave %v", err)
	}
}

func TestAddresses(t *testing.T) {
	c, v := privateClient(t)
	v.Reply("GET api.bybit.com/v5/asset/deposit/query-address", 200, ok(`{"coin":"USDT","chains":[
		{"chainType":"TRC20","addressDeposit":"TX1","tagDeposit":"","chain":"TRX","contractAddress":"gjLj6t"},{"chain":"ETH","addressDeposit":""}]}`))
	v.Reply("GET api.bybit.com/v5/asset/deposit/query-sub-member-address", 200, ok(`{"coin":"USDT","chains":{"chainType":"TRC20","addressDeposit":"TX2","tagDeposit":"7","chain":"TRX","contractAddress":"gjLj6t"}}`))
	q := base.AddressQuery{Chains: map[string][]string{"USDT": {"TRX"}}}
	got, err := c.Addresses(context.Background(), q)
	if err != nil || len(got) != 1 || got[0].Address != "TX1" || got[0].Contract != "gjLj6t" {
		t.Errorf("own addresses = %+v, %v", got, err)
	}
	q.SubUID = "592334"
	got, err = c.Addresses(context.Background(), q)
	if err != nil || len(got) != 1 || got[0].Address != "TX2" || got[0].Tag != "7" {
		t.Errorf("the sub-account's addresses = %+v, %v", got, err)
	}
	if s := v.Only("GET api.bybit.com/v5/asset/deposit/query-sub-member-address").Query; s.Get("subMemberId") != "592334" || s.Get("chainType") != "TRX" {
		t.Errorf("asked %v", s)
	}
}
