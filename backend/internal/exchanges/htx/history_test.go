package htx

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const historyRoute = "GET api.hbdm.vn/v5/market/funding_rate_history"

// The fake venue holds 25 settlements and answers as HTX is said to: the newest
// rows of the range, newest first, end_time left out, and an error under HTTP 200
// for a limit over 100.
func TestFundingSettlementsPagesThroughTheWindow(t *testing.T) {
	start := time.Unix(1_796_688_000, 0).UTC()
	var held []int64 // oldest first, in milliseconds
	for i := range 25 {
		held = append(held, start.Add(time.Duration(i)*8*time.Hour).UnixMilli())
	}
	c, v := fakeClient(t)
	v.Handle(historyRoute, func(r privatetest.Request) (int, string) {
		from, _ := strconv.ParseInt(r.Query.Get("start_time"), 10, 64)
		to, _ := strconv.ParseInt(r.Query.Get("end_time"), 10, 64)
		limit, _ := strconv.Atoi(r.Query.Get("limit"))
		if limit < 1 || limit > historyPageMax {
			return 200, `{"code":"1067","message":"limit","data":null}`
		}
		page := []string{}
		for _, at := range slices.Backward(held) {
			if at >= from && at < to && len(page) < limit {
				page = append(page, `{"contract_code":"`+r.Query.Get("contract_code")+`","funding_rate":"0.0001","funding_time":"`+
					strconv.FormatInt(at, 10)+`","funding_fee_type":"normal"}`)
			}
		}
		return 200, `{"code":"200","message":"Success","data":[` + strings.Join(page, ",") + `]}`
	})
	until := time.UnixMilli(held[len(held)-1]).UTC()

	// 5 and 25 end on a full page.
	for _, size := range []int{4, 5, 25, historyPageMax} {
		c.historyPage = size
		v.Forget()
		got, err := c.FundingSettlements(context.Background(), btc, start, until)
		if err != nil {
			t.Fatalf("page size %d: %v", size, err)
		}
		var at []int64
		for _, s := range got {
			at = append(at, s.SettledAt.UnixMilli())
			if s.Rate.String() != "0.0001" || s.Symbol != btc || s.ExchangeID != "htx" {
				t.Errorf("settlement %+v", s)
			}
		}
		// The last one, at until itself, is there although end_time is left out.
		if !slices.Equal(at, held) {
			t.Errorf("page size %d: %d settlements, want %d", size, len(at), len(held))
		}
	}

	first := v.Sent(historyRoute)[0].Query
	for key, want := range map[string]string{
		"contract_code": "BTC-USDT",
		"limit":         "100",
		"start_time":    strconv.FormatInt(start.UnixMilli(), 10),
		"end_time":      strconv.FormatInt(until.UnixMilli()+1000, 10),
	} {
		if first.Get(key) != want {
			t.Errorf("first request: %s = %q, want %q", key, first.Get(key), want)
		}
	}
}

// A dividend is paid at the time of an ordinary settlement and adds to it.
func TestFundingSettlementsAddsADividend(t *testing.T) {
	c, v := fakeClient(t)
	v.Reply(historyRoute, 200, `{"code":"200","data":[
		{"contract_code":"NVDA-USDT","funding_rate":"0.0001","funding_time":"1796688000000","funding_fee_type":"normal"},
		{"contract_code":"NVDA-USDT","funding_rate":"-0.0005","funding_time":"1796688000000","funding_fee_type":"dividend_settlement"}]}`)
	at := time.Unix(1_796_688_000, 0)
	got, err := c.FundingSettlements(context.Background(), nvda, at, at)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Rate.String() != "-0.0004" {
		t.Errorf("got %+v, want one settlement of -0.0004", got)
	}
}

// An error HTX puts in a reply with HTTP 200 must not read as an empty history,
// which the collector would keep as "nothing was paid".
func TestAnErrorInAReplyIsNotAnEmptyHistory(t *testing.T) {
	at := time.Unix(1_796_688_000, 0)
	for _, code := range []string{`"1067"`, `"4321"`, `4321`} {
		c, v := fakeClient(t)
		v.Reply(historyRoute, 200, `{"code":`+code+`,"message":"no","data":null}`)
		if got, err := c.FundingSettlements(context.Background(), btc, at, at.Add(time.Hour)); err == nil {
			t.Errorf("code %s: got %v and no error", code, got)
		}
	}
	c, v := fakeClient(t)
	v.Reply(historyRoute, 200, `{"code":200,"data":[]}`)
	if got, err := c.FundingSettlements(context.Background(), btc, at, at.Add(time.Hour)); err != nil || got == nil || len(got) != 0 {
		t.Errorf("no settlements: %v, %v, want an empty slice", got, err)
	}
}
