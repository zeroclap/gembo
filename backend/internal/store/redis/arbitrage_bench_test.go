package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// benchSymbols and benchVenues make a store of the size of the live one in
// December 2026: four venues, 6 pairs of them for each of 570 symbols, about
// 3,400 stored rows of each strategy (issue #203).
const (
	benchSymbols = 570
)

var benchVenues = []string{"binance", "bybit", "gate", "okx"}

// seedBench stores both strategies' rows for every pair of venues of every
// symbol, and returns the size of one funding row as it is stored.
func seedBench(b *testing.B, s *Store) (rowBytes int) {
	b.Helper()
	ctx := context.Background()
	for i := 0; i < benchSymbols; i++ {
		symbol := fmt.Sprintf("C%03d/USDT:USDT", i)
		if i == 0 {
			symbol = "BTC/USDT:USDT"
		}
		for x := 0; x < len(benchVenues); x++ {
			for y := x + 1; y < len(benchVenues); y++ {
				for _, a := range []domain.Arbitrage{fundingRow(symbol, benchVenues[x], benchVenues[y]), spreadRow(symbol, benchVenues[x], benchVenues[y])} {
					if err := s.SetArbitrage(ctx, a); err != nil {
						b.Fatal(err)
					}
					if a.Type == domain.ArbitrageTypeFunding && rowBytes == 0 {
						raw, _ := json.Marshal(a)
						rowBytes = len(raw)
					}
				}
			}
		}
	}
	return rowBytes
}

// BenchmarkLookupOfOneSymbol is what the API does to answer for one pair of
// one strategy over a store of the live size (issue #232). Before the query it
// read and unmarshalled every stored row (79 ms and 48 MB a lookup on an Apple
// M-series machine, in a container, with Redis beside it); with it, 0.7 ms and
// 0.5 MB.
func BenchmarkLookupOfOneSymbol(b *testing.B) {
	rc := testRedis(b)
	s := New(rc)
	ctx := context.Background()
	rowBytes := seedBench(b, s)
	b.Logf("%d stored rows, a funding row of %d bytes", benchSymbols*len(benchVenues)*(len(benchVenues)-1)/2*2, rowBytes)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, err := s.ListArbitrage(ctx, store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Symbol: "BTC/USDT:USDT"})
		if err != nil {
			b.Fatal(err)
		}
		if len(page.Rows) != 6 {
			b.Fatalf("found %d rows of BTC, want 6", len(page.Rows))
		}
	}
}

// BenchmarkReadOfEveryRowByPages is the list of a strategy read a page at a time,
// as gembo reads it (issue #231), over the same store.
func BenchmarkReadOfEveryRowByPages(b *testing.B) {
	rc := testRedis(b)
	s := New(rc)
	ctx := context.Background()
	seedBench(b, s)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		q := store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: 500}
		rows := 0
		for {
			page, err := s.ListArbitrage(ctx, q)
			if err != nil {
				b.Fatal(err)
			}
			rows += len(page.Rows)
			if page.Next == "" {
				break
			}
			q.After = page.Next
		}
		if want := benchSymbols * len(benchVenues) * (len(benchVenues) - 1) / 2; rows != want {
			b.Fatalf("read %d rows, want %d", rows, want)
		}
	}
}
