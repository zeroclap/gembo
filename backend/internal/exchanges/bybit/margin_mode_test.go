// The margin mode on Bybit's positions, against canned replies (issue #352).

package bybit

import (
	"context"
	"strconv"
	"strings"
	"testing"
)

func accountInfo(status int, mode string) string {
	return `{"retCode":0,"retMsg":"OK","result":{"unifiedMarginStatus":` + strconv.Itoa(status) +
		`,"marginMode":"` + mode + `"},"time":1700000000000}`
}

func TestPositionsStateTheAccountsMarginMode(t *testing.T) {
	for name, tc := range map[string]struct {
		status    int
		mode      string
		tradeMode string
		want      string
	}{
		"unified isolated":   {status: 5, mode: "ISOLATED_MARGIN", tradeMode: "0", want: "isolated"},
		"unified cross":      {status: 5, mode: "REGULAR_MARGIN", tradeMode: "0", want: "cross"},
		"portfolio":          {status: 6, mode: "PORTFOLIO_MARGIN", tradeMode: "0", want: "cross"},
		"unknown":            {status: 5, mode: "SOMETHING_NEW", tradeMode: "0", want: ""},
		"classic isolated":   {status: 1, mode: "REGULAR_MARGIN", tradeMode: "1", want: "isolated"},
		"classic cross":      {status: 1, mode: "ISOLATED_MARGIN", tradeMode: "0", want: "cross"},
		"classic and silent": {status: 1, mode: "REGULAR_MARGIN", tradeMode: "7", want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routeAccountInfo, 200, accountInfo(tc.status, tc.mode))
			row := strings.Replace(positionRow("BTCUSDT", "Buy", "0.01"), `"tradeMode":1`, `"tradeMode":`+tc.tradeMode, 1)
			v.Reply(routePositionList, 200, positionList(row))

			open, err := c.FetchPositions(context.Background())
			if err != nil || len(open) != 1 {
				t.Fatalf("got %+v, %v", open, err)
			}
			if open[0].MarginMode != tc.want {
				t.Errorf("margin mode = %q, want %q", open[0].MarginMode, tc.want)
			}
			one, err := c.FetchPosition(context.Background(), btc)
			if err != nil || one == nil || one.MarginMode != tc.want {
				t.Errorf("one position = %+v, %v, want mode %q", one, err, tc.want)
			}
		})
	}
}

// The account is asked once a minute, not for every read, and not for an account
// that holds nothing.
func TestTheAccountsMarginModeIsKept(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeAccountInfo, 200, accountInfo(5, "ISOLATED_MARGIN"))
	v.Reply(routePositionList, 200, positionList())
	if _, err := c.FetchPositions(context.Background()); err != nil {
		t.Fatal(err)
	}
	// CCXT asks the account info itself for some calls; what is counted is what
	// the reads of the mode add.
	before := len(v.Sent(routeAccountInfo))

	v.Reply(routePositionList, 200, positionList(positionRow("BTCUSDT", "Buy", "0.01")))
	for range 3 {
		if _, err := c.FetchPositions(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if asked := len(v.Sent(routeAccountInfo)) - before; asked != 1 {
		t.Errorf("the account was asked %d times for three reads, want once", asked)
	}

	c.margin.forget()
	if _, err := c.FetchPositions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if asked := len(v.Sent(routeAccountInfo)) - before; asked != 2 {
		t.Errorf("after a change of the mode the account was asked %d times, want twice", asked)
	}
}

// A mode that cannot be read is unknown, and the positions are still read.
func TestAMarginModeThatCannotBeReadIsUnknown(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeAccountInfo, 200, `{"retCode":10004,"retMsg":"error sign!","result":{},"time":1700000000000}`)
	v.Reply(routePositionList, 200, positionList(positionRow("BTCUSDT", "Buy", "0.01")))

	open, err := c.FetchPositions(context.Background())
	if err != nil || len(open) != 1 || open[0].MarginMode != "" {
		t.Errorf("got %+v, %v; want the position with no margin mode", open, err)
	}
}
