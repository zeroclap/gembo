package hyperliquid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/accounttest"
)

func TestInspectKey(t *testing.T) {
	c, v, agent := privateClient(t)
	const master = "0x2222222222222222222222222222222222222222"
	uid := strings.ToLower(mainWallet)
	roles := func(account, agentRole string) {
		v.handle("userRole", func(body map[string]any) (int, string) {
			if body["user"] == strings.ToLower(agent.Hex()) {
				return 200, agentRole
			}
			if body["user"] != uid {
				t.Errorf("asked about %v", body["user"])
			}
			return 200, account
		})
	}
	agentOf := func(user string) string { return `{"role":"agent","data":{"user":"` + user + `"}}` }

	roles(`{"role":"user"}`, agentOf(uid))
	got, err := c.InspectKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	accounttest.Equal(t, "key", accounttest.Key(got), uid+" wallet parent= read=yes trade=yes wallets=? accounts=? withdraw=no ip=? expires=none")

	roles(`{"role":"subAccount","data":{"master":"`+master+`"}}`, agentOf(master))
	if got, err = c.InspectKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	accounttest.Equal(t, "a sub-account", accounttest.Key(got), uid+" sub parent="+master+" read=yes trade=yes wallets=? accounts=? withdraw=no ip=? expires=none")

	for name, agentRole := range map[string]string{"another account's": agentOf(master), "not approved": `{"role":"missing"}`, "unreadable": `{}`} {
		roles(`{"role":"user"}`, agentRole)
		if _, err := c.InspectKey(context.Background()); err == nil {
			t.Errorf("an API wallet that is %s was taken", name)
		}
	}
}

func TestWallets(t *testing.T) {
	c, v, _ := privateClient(t)
	v.reply("userAbstraction", 200, `"disabled"`)
	v.reply("spotClearinghouseState", 200, `{"balances":[{"coin":"USDC","token":0,"total":"14.5","hold":"4.5"},{"coin":"HYPE","token":150,"total":"2","hold":"0"}]}`)
	v.reply("clearinghouseState", 200, `{"assetPositions":[],"marginSummary":{"accountValue":"30"},"withdrawable":"25"}`)
	accounttest.Equal(t, "two balances", accounttest.Wallets(c.Wallets(context.Background())), "spot: HYPE=2/2 USDC=14.5/10\ntrading: USDC=30/25")
	// One balance is not shown twice.
	v.reply("userAbstraction", 200, `"unifiedAccount"`)
	accounttest.Equal(t, "one balance", accounttest.Wallets(c.Wallets(context.Background())), "trading: HYPE=2/2 USDC=14.5/10")
	v.reply("userAbstraction", 200, `"somethingNew"`)
	accounttest.Equal(t, "unknown mode", accounttest.Wallets(c.Wallets(context.Background())), "spot: problem\ntrading: problem")
}

func TestMovements(t *testing.T) {
	c, v, _ := privateClient(t)
	me := strings.ToLower(mainWallet)
	const other = "0x2222222222222222222222222222222222222222"
	ms := time.Now().Add(-time.Hour).UnixMilli()
	var rows []string
	for i, delta := range []string{
		`{"type":"deposit","usdc":"100"}`,
		`{"type":"withdraw","usdc":"9","fee":"1"}`,
		`{"type":"accountClassTransfer","usdc":"5","toPerp":false}`,
		`{"type":"internalTransfer","usdc":"6","user":"` + me + `","destination":"` + other + `","fee":"1"}`,
		`{"type":"spotTransfer","token":"HYPE","amount":"7","user":"` + other + `","destination":"` + me + `","fee":"0"}`,
		`{"type":"send","token":"USDC","amount":"8","user":"` + me + `","destination":"` + me + `","sourceDex":"spot","destinationDex":""}`,
		`{"type":"vaultDeposit","usdc":"3"}`,
		`{"type":"rewardsClaim","amount":"1","token":"USDC"}`,
	} {
		rows = append(rows, fmt.Sprintf(`{"time":%d,"hash":"0x%d","delta":%s}`, ms+int64(i), i, delta))
	}
	v.reply("userAbstraction", 200, `"disabled"`)
	v.reply("userNonFundingLedgerUpdates", 200, "["+strings.Join(rows, ",")+"]")

	var lines []string
	keys := map[string]bool{}
	for _, kind := range domain.MovementKinds {
		got, err := c.Movements(context.Background(), base.MovementQuery{Kind: kind, Since: time.Now().Add(-5 * 24 * time.Hour), Until: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		for i := range got {
			keys[got[i].VenueID] = true
			got[i].VenueID = got[i].VenueStatus
		}
		lines = append(lines, accounttest.Movements(got))
	}
	accounttest.Equal(t, "movements", strings.Join(lines, "\n"), `
		deposit deposit 100 USDC [>trading] fee=? done
		withdrawal withdraw 9 USDC [trading>] fee=1 done
		wallet accountClassTransfer 5 USDC [trading>spot] fee=? done
		wallet send 8 USDC [spot>trading] fee=? done
		wallet vaultDeposit 3 USDC [trading>vault] fee=? done
		account internalTransfer 6 USDC [trading>] fee=1 done
		account spotTransfer 7 HYPE [>spot] fee=? done`)

	// A movement's id is its row's key in the ledger, by which the two are matched.
	entries, _, err := c.transfersPage(span{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Type != "rewardsClaim" && !keys[e.Key] {
			t.Errorf("the ledger's %s has no movement with its key", e.Type)
		}
	}
}

func TestMovementsReadsEveryPage(t *testing.T) {
	c, v, _ := privateClient(t)
	first := time.Now().Add(-time.Hour).UnixMilli()
	const total = fundingPageMax + 20
	v.reply("userAbstraction", 200, `"disabled"`)
	v.handle("userNonFundingLedgerUpdates", func(body map[string]any) (int, string) {
		since, _ := body["startTime"].(float64)
		rows := []map[string]any{}
		for i := 0; i < total && len(rows) < fundingPageMax; i++ {
			if at := first + int64(i); at >= int64(since) {
				rows = append(rows, map[string]any{"time": at, "hash": fmt.Sprint("0x", i), "delta": map[string]any{"type": "deposit", "usdc": "1"}})
			}
		}
		out, _ := json.Marshal(rows)
		return 200, string(out)
	})
	if n := strings.Count(accounttest.Read(t, c, domain.MovementDeposit, "", 5), "\n") + 1; n != total {
		t.Errorf("read %d deposits, want %d", n, total)
	}
}

func TestWhatHyperliquidDoesNotServe(t *testing.T) {
	c, _, _ := privateClient(t)
	var un base.Unavailable
	if _, err := c.Networks(context.Background(), nil); !errors.As(err, &un) {
		t.Errorf("networks: %v", err)
	}
	if _, err := c.Addresses(context.Background(), base.AddressQuery{}); !errors.As(err, &un) {
		t.Errorf("addresses: %v", err)
	}
}
