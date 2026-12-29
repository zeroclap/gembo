package exchanges

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/venuetest"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

// What is served as change_24h must match the venue's own rolling 24 h fields
// in its recorded reply (issue #31). The live counterpart is each venue's
// ticker integration test.
func TestRecordedChange24hMatchesTheVenuesFields(t *testing.T) {
	for _, venue := range []string{"binance", "bybit", "gate", "okx"} {
		t.Run(venue, func(t *testing.T) {
			fx, err := replay.LoadVenueFixtures(venue, filepath.Join(venue, "testdata", "fixtures"))
			if err != nil {
				t.Fatalf("load recording: %v", err)
			}
			if len(fx.Tickers) == 0 {
				t.Fatal("recording has no tickers")
			}
			for symbol, raw := range fx.Tickers {
				mapped := ccxtutil.MapTicker(raw, venue, time.Now())
				if err := venuetest.CheckChange24h(venue, raw, mapped); err != nil {
					t.Errorf("%s: %v", symbol, err)
				}
			}
		})
	}
}
