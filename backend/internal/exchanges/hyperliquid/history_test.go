package hyperliquid

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"
)

var historyStart = time.Unix(1_796_688_000, 0).UTC()

// historyVenue is a fake venue holding four hourly settlements of BTC and ETH,
// each a few ms late. It answers as the documentation says: the oldest rows from
// startTime through endTime, oldest first, at most pageSize of them, so that an
// over-full page is cut at the newest end (observed 2026-12-27, issue #246).
func historyVenue(t *testing.T, pageSize int) *infoVenue {
	t.Helper()
	held := map[string][]int64{}
	for _, coin := range []string{"BTC", "ETH"} {
		for i := range 4 {
			held[coin] = append(held[coin], historyStart.Add(time.Duration(i)*time.Hour).UnixMilli()+int64(i))
		}
	}
	v := newInfoVenue(t)
	v.handle("fundingHistory", func(body map[string]any) (int, string) {
		coin, _ := body["coin"].(string)
		from, _ := body["startTime"].(float64)
		to, hasEnd := body["endTime"].(float64)
		page := "["
		n := 0
		for i, at := range held[coin] {
			if at < int64(from) || (hasEnd && at > int64(to)) || n == pageSize {
				continue
			}
			if n++; n > 1 {
				page += ","
			}
			page += fmt.Sprintf(`{"coin":%q,"fundingRate":"0.0000%d","premium":"0.0001","time":%d}`, coin, i+1, at)
		}
		return 200, page + "]"
	})
	return v
}

func historyClient(t *testing.T) (*Client, *infoVenue) {
	t.Helper()
	v := historyVenue(t, 3)
	c := v.client()
	c.historyPage = 3
	return c, v
}

// A window holding more than a page is read whole: the page that ends in the
// middle is followed by one that starts at its last time, which holds that row
// again, and the row counts once.
func TestFundingSettlementsReadsMoreThanOnePage(t *testing.T) {
	c, v := historyClient(t)
	since, until := historyStart, historyStart.Add(4*time.Hour)

	got, err := c.FundingSettlements(context.Background(), btc, since, until)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d settlements %v, want the 4 held", len(got), got)
	}
	for i, s := range got {
		if want := historyStart.Add(time.Duration(i) * time.Hour); !s.SettledAt.Equal(want) {
			t.Errorf("settlement %d at %s, want %s (whole seconds, oldest first)", i, s.SettledAt, want)
		}
		if want := dec("0.0000" + strconv.Itoa(i+1)); !s.Rate.Equal(want) {
			t.Errorf("settlement %d rate %s, want %s", i, s.Rate, want)
		}
		if s.ExchangeID != exchangeID || s.Symbol != btc {
			t.Errorf("settlement %d is %s %s", i, s.ExchangeID, s.Symbol)
		}
	}

	sent := v.asked("fundingHistory")
	if len(sent) != 2 {
		t.Fatalf("%d requests, want 2 pages of at most 3 rows", len(sent))
	}
	if first := sent[0]; first["coin"] != "BTC" ||
		first["startTime"] != float64(since.UnixMilli()) ||
		first["endTime"] != float64(until.Unix()*1000+999) {
		t.Errorf("first request = %v, want BTC from the start through the end of the last second", first)
	}
}

// Only the contract asked for is read, an empty window is empty, and a contract
// the venue does not list is an error and never "nothing paid".
func TestFundingSettlementsOfOneContractAndEdges(t *testing.T) {
	c, _ := historyClient(t)

	got, err := c.FundingSettlements(context.Background(), eth, historyStart, historyStart.Add(time.Hour))
	if err != nil || len(got) != 2 || got[0].Symbol != eth {
		t.Errorf("ETH over an hour = %v, %v, want its 2 settlements", got, err)
	}

	none, err := c.FundingSettlements(context.Background(), btc, historyStart.Add(time.Second), historyStart.Add(2*time.Second))
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("an empty window = %#v, %v, want an empty slice", none, err)
	}

	if _, err := c.FundingSettlements(context.Background(), "NOSUCH/USDT:USDT", historyStart, historyStart.Add(time.Hour)); err == nil {
		t.Error("an unlisted contract: no error")
	}
	if _, err := c.FundingSettlements(context.Background(), "BTC/USDC:USDC", historyStart, historyStart.Add(time.Hour)); err == nil {
		t.Error("CCXT's name of a contract priced in USDT: no error")
	}
	if _, err := c.FundingSettlements(context.Background(), btc, historyStart.Add(time.Hour), historyStart); err == nil {
		t.Error("a window that ends before it starts: no error")
	}
}

// One contract has one row per settlement, so a whole page of one time means the
// venue is not paging as expected: the read ends with an error, not a loop.
func TestFundingSettlementsStopsOnAPageOfOneInstant(t *testing.T) {
	c, v := historyClient(t)
	row := `{"coin":"BTC","fundingRate":"0.0001","time":1796688000000}`
	v.reply("fundingHistory", 200, "["+row+","+row+","+row+"]")
	if got, err := c.FundingSettlements(context.Background(), btc, historyStart, historyStart.Add(30*time.Hour)); err == nil {
		t.Errorf("got %v, want an error", got)
	}
}

// A contract Gembo names otherwise than the venue is asked for by the venue's
// name.
func TestFundingSettlementsAsksForTheVenuesCoin(t *testing.T) {
	c, v := historyClient(t)
	if _, err := c.FundingSettlements(context.Background(), pepe, historyStart, historyStart.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if sent := v.asked("fundingHistory"); len(sent) != 1 || sent[0]["coin"] != "kPEPE" {
		t.Errorf("asked %v, want kPEPE", sent)
	}
}
