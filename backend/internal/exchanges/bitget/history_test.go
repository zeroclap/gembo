package bitget

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const historyRoute = "GET api.bitget.com/api/v2/mix/market/history-fund-rate"

// historyVenue is a fake of the funding history call as Bitget documents it
// (not observed: issue #247). It holds n settlements 8 h apart and answers page
// pageNo of at most cap rows, page 1 the newest, newest first, whatever span is
// meant. ignorePage and oldestFirst are venues that are not as documented.
type historyVenue struct {
	cap                     int
	ignorePage, oldestFirst bool

	held []int64 // oldest first, in milliseconds
}

func newHistoryVenue(n, rows int) *historyVenue {
	h := &historyVenue{cap: rows}
	start := time.Unix(1_796_688_000, 0).UTC()
	for i := range n {
		h.held = append(h.held, start.Add(time.Duration(i)*8*time.Hour).UnixMilli())
	}
	return h
}

func (h *historyVenue) client(t *testing.T) (*privatetest.Venue, *Client) {
	t.Helper()
	v := privatetest.New(t)
	v.Reply(contractsRoute, 200, envelope(t, []any{contract("BTC")}))
	v.Handle(historyRoute, func(r privatetest.Request) (int, string) {
		size, _ := strconv.Atoi(r.Query.Get("pageSize"))
		pageNo, _ := strconv.Atoi(r.Query.Get("pageNo"))
		if h.ignorePage {
			pageNo = 1
		}
		size = min(size, h.cap)
		ordered := slices.Clone(h.held)
		if !h.oldestFirst {
			slices.Reverse(ordered)
		}
		page := []any{}
		for i := max(pageNo-1, 0) * size; i < len(ordered) && len(page) < size; i++ {
			page = append(page, map[string]any{
				"symbol": r.Query.Get("symbol"), "fundingRate": "0.0001",
				"fundingTime": strconv.FormatInt(ordered[i], 10),
			})
		}
		return 200, envelope(t, page)
	})
	return v, fakeClient(v)
}

func (h *historyVenue) window(last int) (since, until time.Time) {
	return time.UnixMilli(h.held[len(h.held)-last]).UTC(), time.UnixMilli(h.held[len(h.held)-1]).UTC()
}

func settledAt(t *testing.T, c *Client, since, until time.Time) []int64 {
	t.Helper()
	got, err := c.FundingSettlements(context.Background(), btc, since, until)
	if err != nil {
		t.Fatal(err)
	}
	at := []int64{}
	for _, s := range got {
		at = append(at, s.SettledAt.UnixMilli())
		if s.Rate.String() != "0.0001" || s.Symbol != btc || s.ExchangeID != "bitget" {
			t.Errorf("settlement %+v", s)
		}
	}
	return at
}

func TestFundingSettlementsPagesThroughTheWindow(t *testing.T) {
	h := newHistoryVenue(250, historyPage)
	v, c := h.client(t)

	since, until := h.window(250)
	if at := settledAt(t, c, since, until); !slices.Equal(at, h.held) {
		t.Errorf("%d settlements, want all %d", len(at), len(h.held))
	}
	sent := v.Sent(historyRoute)
	if len(sent) != 3 {
		t.Errorf("%d requests, want 3 pages of up to 100", len(sent))
	}
	for key, want := range map[string]string{
		"symbol": "BTCUSDT", "productType": "USDT-FUTURES", "pageSize": "100", "pageNo": "1",
	} {
		if got := sent[0].Query.Get(key); got != want {
			t.Errorf("first request: %s = %q, want %q", key, got, want)
		}
	}

	// The pages are known to go back in time, so a window the first one covers
	// takes that one only.
	v.Forget()
	since, until = h.window(21)
	if at := settledAt(t, c, since, until); !slices.Equal(at, h.held[250-21:]) {
		t.Errorf("%d settlements, want the last 21", len(at))
	}
	if n := len(v.Sent(historyRoute)); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

// Until a second page has been seen to be older, the first one is not trusted to
// be the newest.
func TestFundingSettlementsChecksThePageOrderOnce(t *testing.T) {
	h := newHistoryVenue(250, historyPage)
	v, c := h.client(t)
	since, until := h.window(21)
	if at := settledAt(t, c, since, until); !slices.Equal(at, h.held[250-21:]) {
		t.Errorf("%d settlements, want the last 21", len(at))
	}
	if n := len(v.Sent(historyRoute)); n != 2 {
		t.Errorf("%d requests, want the first page and one to check the order", n)
	}
}

// A venue that caps a page lower than asked for must not cut the history short.
func TestFundingSettlementsReadsPastAShortPage(t *testing.T) {
	h := newHistoryVenue(100, 20)
	_, c := h.client(t)
	since, until := h.window(50)
	if at := settledAt(t, c, since, until); !slices.Equal(at, h.held[50:]) {
		t.Errorf("%d settlements, want the last 50", len(at))
	}
}

// A contract younger than the window ends on an empty page.
func TestFundingSettlementsOfAShortHistory(t *testing.T) {
	h := newHistoryVenue(5, historyPage)
	v, c := h.client(t)
	_, until := h.window(1)
	since := until.Add(-30 * 24 * time.Hour)
	if at := settledAt(t, c, since, until); !slices.Equal(at, h.held) {
		t.Errorf("%d settlements, want 5", len(at))
	}
	if n := len(v.Sent(historyRoute)); n != 2 {
		t.Errorf("%d requests, want the page and the empty one", n)
	}

	_, c = newHistoryVenue(0, historyPage).client(t)
	if at := settledAt(t, c, since, until); len(at) != 0 {
		t.Errorf("%d settlements of a contract with none", len(at))
	}
}

// A venue that pages otherwise is an error, never a partial history.
func TestFundingSettlementsRefusesPagesThatDoNotGoBack(t *testing.T) {
	for name, change := range map[string]func(*historyVenue){
		"the page number is ignored": func(h *historyVenue) { h.ignorePage = true },
		"page 1 is the oldest":       func(h *historyVenue) { h.oldestFirst = true },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHistoryVenue(250, historyPage)
			change(h)
			_, c := h.client(t)
			since, until := h.window(21)
			if got, err := c.FundingSettlements(context.Background(), btc, since, until); err == nil {
				t.Errorf("%d settlements and no error", len(got))
			}
		})
	}
}
