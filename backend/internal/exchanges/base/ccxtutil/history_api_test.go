package ccxtutil

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// venueMarkets is a venue's market list, which each instance loads for itself.
type venueMarkets struct {
	listed []string
	err    error
	loads  int
}

type loadedAPI struct {
	venue *venueMarkets
	id    int
}

func (a *loadedAPI) LoadMarkets(...any) (map[string]ccxt.MarketInterface, error) {
	a.venue.loads++
	if a.venue.err != nil {
		return nil, a.venue.err
	}
	markets := map[string]ccxt.MarketInterface{}
	for _, symbol := range a.venue.listed {
		markets[symbol] = ccxt.MarketInterface{}
	}
	return markets, nil
}

func historyAPI(v *venueMarkets) *HistoryAPI[*loadedAPI] {
	built := 0
	return &HistoryAPI[*loadedAPI]{New: func() *loadedAPI {
		built++
		return &loadedAPI{venue: v, id: built}
	}}
}

func TestANewListingReplacesTheHistoryInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		venue := &venueMarkets{listed: []string{"BTC"}}
		h := historyAPI(venue)

		first, err := h.For("BTC")
		if err != nil || first.id != 1 {
			t.Fatalf("For(BTC) = %+v, %v", first, err)
		}

		venue.listed = []string{"BTC", "NEW"}
		// Too soon after the load: the instance that does not know it is kept.
		time.Sleep(marketsReloadAfter - time.Second)
		if api, err := h.For("NEW"); err != nil || api != first {
			t.Fatalf("For(NEW) before the reload is due = %+v, %v", api, err)
		}
		time.Sleep(time.Second)
		second, err := h.For("NEW")
		if err != nil || second == first {
			t.Fatalf("For(NEW) = %+v, %v, want a new instance", second, err)
		}
		// Known now, and the old contract still is: nothing else is loaded.
		time.Sleep(24 * time.Hour)
		for _, symbol := range []string{"BTC", "NEW", ""} {
			if api, err := h.For(symbol); err != nil || api != second {
				t.Errorf("For(%q) = %+v, %v", symbol, api, err)
			}
		}
		if venue.loads != 2 {
			t.Errorf("%d loads, want 2", venue.loads)
		}
	})
}

func TestAFailedLoadIsNotRepeatedAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		down := errors.New("venue down")
		venue := &venueMarkets{listed: []string{"BTC"}, err: down}
		h := historyAPI(venue)

		for range 100 {
			if _, err := h.For("BTC"); !errors.Is(err, down) {
				t.Fatalf("For(BTC) = %v", err)
			}
		}
		if venue.loads != 1 {
			t.Fatalf("%d loads for 100 reads, want 1", venue.loads)
		}
		time.Sleep(marketsLoadRetry)
		venue.err = nil
		api, err := h.For("BTC")
		if err != nil || api == nil {
			t.Fatalf("For(BTC) after the venue is back = %+v, %v", api, err)
		}

		// A later reload that fails leaves the loaded instance serving what it
		// knows, and says why it cannot serve what it does not.
		venue.err = down
		time.Sleep(marketsReloadAfter)
		if _, err := h.For("NEW"); !errors.Is(err, down) {
			t.Errorf("For(NEW) = %v", err)
		}
		if got, err := h.For("BTC"); err != nil || got != api {
			t.Errorf("For(BTC) = %+v, %v", got, err)
		}
	})
}

func TestEveryPageWaitsForItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := pacer.With(context.Background(), pacer.New(1, time.Second))
		w := HistoryWindow{SinceMs: 1_000, UntilMs: 9_999}
		row := func(ms int64) []ccxt.FundingRateHistory {
			return []ccxt.FundingRateHistory{{Timestamp: &ms}}
		}
		start := time.Now()
		var newest, oldest []time.Duration

		page := int64(3)
		if _, err := ReadNewestFirst(ctx, w, 1, func(int64) ([]ccxt.FundingRateHistory, error) {
			newest = append(newest, time.Since(start))
			page--
			if page < 0 {
				return nil, nil
			}
			return row(2_000 + page*1_000), nil
		}); err != nil {
			t.Fatal(err)
		}
		page = 0
		if _, err := ReadOldestFirst(ctx, w, 1, func(int64) ([]ccxt.FundingRateHistory, error) {
			oldest = append(oldest, time.Since(start))
			page++
			if page > 2 {
				return nil, nil
			}
			return row(page * 2_000), nil
		}, nil); err != nil {
			t.Fatal(err)
		}

		s := time.Second
		if want := []time.Duration{0, s, 2 * s, 3 * s}; !slices.Equal(newest, want) {
			t.Errorf("newest-first pages at %v, want %v", newest, want)
		}
		if want := []time.Duration{4 * s, 5 * s, 6 * s}; !slices.Equal(oldest, want) {
			t.Errorf("oldest-first pages at %v, want %v", oldest, want)
		}
	})
}
