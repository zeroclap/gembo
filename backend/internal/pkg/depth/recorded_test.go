package depth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// The order books each venue's integration tests recorded, as CCXT returned
// them, with the contract size from the same recording. They are the check that
// the walk reads real replies right: the levels are best first, and their sizes
// are contracts, not base units.

// recordedUnits bounds what the recorded levels of both sides together hold, in
// base units. Fifty levels of these two markets hold some tens of BTC and some
// hundreds of ETH. Read without the contract size, OKX's BTC would be 100 times
// that and Gate's 10,000 times.
var recordedUnits = map[string]struct{ min, max string }{
	"BTC": {"0.1", "500"},
	"ETH": {"1", "5000"},
}

// deeperCeilings replaces recordedUnits' ceiling for a book deeper than that.
// HTX's fifty levels held 3,700 to 5,700 ETH (2026-12-27); its ETH contract is a
// hundredth, so sizes read without it are still far over. Hyperliquid's twenty
// levels held 8,000 ETH (2026-12-27), and its sizes are in ETH: what traded in a
// minute summed to the candle's volume.
var deeperCeilings = map[string]map[string]string{"htx": {"ETH": "20000"}, "hyperliquid": {"ETH": "20000"}}

// contractSizes is what one BTC and one ETH contract hold at each venue.
var contractSizes = map[string]map[string]string{
	"aster":       {"BTC": "1", "ETH": "1"},
	"binance":     {"BTC": "1", "ETH": "1"},
	"bitget":      {"BTC": "1", "ETH": "1"},
	"bybit":       {"BTC": "1", "ETH": "1"},
	"gate":        {"BTC": "0.0001", "ETH": "0.01"},
	"htx":         {"BTC": "0.001", "ETH": "0.01"},
	"hyperliquid": {"BTC": "1", "ETH": "1"},
	"kucoin":      {"BTC": "0.001", "ETH": "0.01"},
	"okx":         {"BTC": "0.01", "ETH": "0.1"},
}

// unrecorded are the venues listed above that have no recording yet
// (internal/e2epublic's recordingPending says why).
var unrecorded = map[string]bool{"bitget": true}

func readFixture(t *testing.T, venue, name string, into any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "exchanges", venue, "testdata", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatalf("%s %s: %v", venue, name, err)
	}
}

// recordedBooks reads venue's recording. A level is [price, size], and OKX's
// states a third number, which is not a size.
func recordedBooks(t *testing.T, venue string) map[string]Book {
	t.Helper()
	var raw map[string]struct{ Bids, Asks [][]decimal.Decimal }
	var markets map[string]struct{ ContractSize decimal.Decimal }
	readFixture(t, venue, "order_book.json", &raw)
	readFixture(t, venue, "markets.json", &markets)

	side := func(rows [][]decimal.Decimal) []Level {
		out := make([]Level, 0, len(rows))
		for i, row := range rows {
			if len(row) < 2 || !row[0].IsPositive() || !row[1].IsPositive() {
				t.Fatalf("%s: level %d is %v, not a price and a size", venue, i, row)
			}
			out = append(out, Level{Price: row[0], Amount: row[1]})
		}
		return out
	}
	books := map[string]Book{}
	for symbol, b := range raw {
		books[symbol] = Book{Bids: side(b.Bids), Asks: side(b.Asks), ContractSize: markets[symbol].ContractSize}
	}
	return books
}

func TestRecordedBooks(t *testing.T) {
	for venue, sizes := range contractSizes {
		t.Run(venue, func(t *testing.T) {
			if _, err := os.Stat(filepath.Join("..", "..", "exchanges", venue, "testdata", "fixtures")); os.IsNotExist(err) {
				// internal/e2epublic requires a reason for that (recordingPending).
				t.Skip("no recording yet")
			}
			books := recordedBooks(t, venue)
			for base, bounds := range recordedUnits {
				symbol := ccxtutil.PerpetualSymbol(venue, base)
				book, ok := books[symbol]
				if !ok {
					t.Fatalf("%s: not recorded", symbol)
				}
				if !book.ContractSize.Equal(dec(sizes[base])) {
					t.Errorf("%s: contract size %s, want %s", symbol, book.ContractSize, sizes[base])
				}
				checkRecordedOrder(t, symbol, book)

				if ceiling, ok := deeperCeilings[venue][base]; ok {
					bounds.max = ceiling
				}
				held := decimal.Zero
				for _, l := range append(append([]Level{}, book.Bids...), book.Asks...) {
					held = held.Add(l.Amount.Mul(book.ContractSize))
				}
				if held.LessThan(dec(bounds.min)) || held.GreaterThan(dec(bounds.max)) {
					t.Errorf("%s: the levels hold %s, want %s to %s: the contract size is not applied, or the recording is not what it was",
						symbol, held, bounds.min, bounds.max)
				}

				// A hundred dollars fills near the best price, both ways.
				mid, ok := book.Mid()
				if !ok {
					t.Fatalf("%s: no mid", symbol)
				}
				qty := dec("100").Div(mid)
				w, err := WalkPair(book, book, qty)
				if err != nil {
					t.Fatalf("%s: %v", symbol, err)
				}
				for name, leg := range map[string]Result{"buy": w.LongIn, "sell": w.ShortIn} {
					if leg.Exhausted || leg.ImpactPct.Decimal.GreaterThan(dec("0.1")) {
						t.Errorf("%s: %s of $100: exhausted %v, impact %s%%", symbol, name, leg.Exhausted, show(leg.ImpactPct))
					}
				}
				// All that is there fills, and no more.
				all := decimal.Zero
				for _, l := range book.Asks {
					all = all.Add(l.Amount.Mul(book.ContractSize))
				}
				for qty, exhausted := range map[string]bool{all.String(): false, all.Mul(dec("1.01")).String(): true} {
					res, err := Fill(book.Asks, mid, book.ContractSize, dec(qty))
					if err != nil || res.Exhausted != exhausted || !res.Filled.Equal(all) {
						t.Errorf("%s: %s of the %s there: exhausted %v filled %s (%v), want %v %s",
							symbol, qty, all, res.Exhausted, res.Filled, err, exhausted, all)
					}
				}
			}
		})
	}
}

// checkRecordedOrder asserts that each side is best price first and that the
// book is not crossed.
func checkRecordedOrder(t *testing.T, symbol string, b Book) {
	t.Helper()
	if len(b.Bids) < 5 || len(b.Asks) < 5 {
		t.Fatalf("%s: %d bids and %d asks, want at least 5 of each", symbol, len(b.Bids), len(b.Asks))
	}
	for i := 1; i < len(b.Bids); i++ {
		if !b.Bids[i].Price.LessThan(b.Bids[i-1].Price) {
			t.Errorf("%s: bids are not in falling order at level %d", symbol, i)
		}
	}
	for i := 1; i < len(b.Asks); i++ {
		if !b.Asks[i].Price.GreaterThan(b.Asks[i-1].Price) {
			t.Errorf("%s: asks are not in rising order at level %d", symbol, i)
		}
	}
	if !b.Bids[0].Price.LessThan(b.Asks[0].Price) {
		t.Errorf("%s: the best bid %s is not below the best ask %s", symbol, b.Bids[0].Price, b.Asks[0].Price)
	}
}
