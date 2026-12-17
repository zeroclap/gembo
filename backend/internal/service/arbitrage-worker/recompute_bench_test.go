package arbitrageworker

// BenchmarkRecompute is what one full recompute costs as venues are added
// (issue #254, task 1 of #240). It runs the worker's calculators, behind the
// worker's own Timings, over a real Redis holding synthetic markets, tickers
// and funding rates of benchSymbols symbols listed on every venue.
//
//	go test ./internal/service/arbitrage-worker -run '^$' -bench Recompute -benchtime 1x
//
// It skips when nothing answers on localhost:6379. It uses database 12 and
// empties it.
//
// A symbol on V venues has V(V-1)/2 pairs and each pair has one funding and one
// spread opportunity, so the rows written grow with the square of the venues:
// 4 venues write 9,600, 8 write 44,800 and 12 write 105,600. The live
// store is smaller than that, since not every venue lists every symbol (about
// 3,400 rows of each strategy for 4 venues and 570 symbols, see
// internal/store/redis/arbitrage_bench_test.go): the figures here are the growth
// with venues, not the live cost. Read rows/op next to the time.
//
// Metrics, besides the time of a whole recompute (funding, then spread):
//
//	rows/op        opportunities written
//	load_ms/op     reading markets, tickers and funding from Redis
//	compute_ms/op  filtering, pairing and calculating
//	write_ms/op    storing every opportunity, one transaction each

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
)

// benchSymbols is the size of the market the bench runs on: about the symbols
// the live venues list.
const benchSymbols = 800

func benchRedis(tb testing.TB) *goredis.Client {
	tb.Helper()
	rc := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DB: 12})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := rc.Ping(ctx).Err(); err != nil {
		_ = rc.Close()
		tb.Skipf("skipping: redis unavailable: %v", err)
	}
	if err := rc.FlushDB(ctx).Err(); err != nil {
		tb.Fatalf("clear the bench database: %v", err)
	}
	tb.Cleanup(func() {
		_ = rc.FlushDB(context.Background()).Err()
		_ = rc.Close()
	})
	return rc
}

// benchWorld is synthetic market data in Redis.
type benchWorld struct {
	st      *redistore.Store
	venues  []string
	symbols []string
}

func newBenchWorld(tb testing.TB, rc *goredis.Client, venues, symbols int) *benchWorld {
	tb.Helper()
	w := &benchWorld{st: redistore.New(rc)}
	for v := range venues {
		w.venues = append(w.venues, fmt.Sprintf("venue%02d", v+1))
	}
	for i := range symbols {
		w.symbols = append(w.symbols, fmt.Sprintf("C%03d/USDT:USDT", i))
	}
	ctx := context.Background()
	for v, venue := range w.venues {
		for i, symbol := range w.symbols {
			m := domain.Market{
				ExchangeID: venue, Symbol: symbol, BaseAsset: fmt.Sprintf("C%03d", i), QuoteAsset: "USDT", SettleAsset: "USDT",
				MarketType: domain.MarketTypePerpetual, Active: true,
				TradingStatus: domain.TradingStatusTrading, AssetClass: domain.AssetClassCrypto,
				NativeID:     fmt.Sprintf("C%03dUSDT-%d", i, v),
				TakerFee:     decimal.RequireFromString("0.0005"),
				MakerFee:     decimal.RequireFromString("0.0002"),
				ContractSize: decimal.NewFromInt(1),
			}
			if err := w.st.SetMarket(ctx, m); err != nil {
				tb.Fatal(err)
			}
		}
	}
	w.refresh(tb)
	return w
}

// refresh stores every ticker and funding rate again, as of now: quotes older
// than the quality policy allows are not paired, and a ticker expires in Redis
// after a minute.
func (w *benchWorld) refresh(tb testing.TB) {
	tb.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	for v, venue := range w.venues {
		for i, symbol := range w.symbols {
			// Each venue's price is a little off the others', each in its own
			// direction, so that no pair is the same as another.
			mid := 10 + float64(i)*0.37
			mid *= 1 + float64((v*5+i*3)%11-5)*0.0004
			t := domain.Ticker{
				ExchangeID: venue, Symbol: symbol,
				Price: decimal.NewFromFloat(mid), Bid: decimal.NewFromFloat(mid * 0.9999), Ask: decimal.NewFromFloat(mid * 1.0001),
				Volume24h:  decimal.NewFromInt(1_000_000),
				UpdatedAt:  now,
				SourceTime: now.Add(-100 * time.Millisecond), ReceivedAt: now, QuoteReceivedAt: now,
			}
			if err := w.st.SetTicker(ctx, t); err != nil {
				tb.Fatal(err)
			}
			fr := domain.FundingRate{
				ExchangeID: venue, Symbol: symbol,
				Rate:            decimal.NewFromFloat(0.0001 + float64((i*7+v*13)%17)*0.00001),
				NextFundingTime: now.Add(time.Hour), IntervalHours: 8,
				UpdatedAt: now, SourceTime: now, FetchedAt: now,
			}
			if err := w.st.SetFundingRate(ctx, fr); err != nil {
				tb.Fatal(err)
			}
		}
	}
}

// rows is how many opportunities a recompute of the world writes: one of each
// strategy for every pair of venues of every symbol.
func (w *benchWorld) rows() int {
	return len(w.symbols) * len(w.venues) * (len(w.venues) - 1) / 2 * 2
}

// recompute is one cycle of the worker, wired as cmd/arbitrage-worker wires it:
// both calculators on Timings, the funding one with the paid history (which, not
// loaded, answers that each pair is not yet backfilled, as it does at start).
func (w *benchWorld) recompute(ctx context.Context, tm *Timings, calc *arbitrage.Calculator, spread *arbitrage.SpreadCalculator) error {
	start := time.Now()
	if err := calc.Recompute(ctx, w.venues); err != nil {
		return err
	}
	tm.phase("funding", start)
	spreadStart := time.Now()
	if err := spread.Recompute(ctx, w.venues); err != nil {
		return err
	}
	tm.phase("spread", spreadStart)
	return nil
}

func (w *benchWorld) calculators(rc *goredis.Client) (*Timings, *arbitrage.Calculator, *arbitrage.SpreadCalculator) {
	log := slog.New(slog.DiscardHandler)
	tm := NewTimings(w.st, time.Minute)
	history := NewFundingHistory(rc, w.st, w.venues, log)
	return tm,
		arbitrage.NewCalculator(tm, log, arbitrage.WithFundingHistory(history)),
		arbitrage.NewSpreadCalculator(tm, log)
}

func BenchmarkRecompute(b *testing.B) {
	for _, venues := range []int{4, 8, 12} {
		b.Run(fmt.Sprintf("venues=%d", venues), func(b *testing.B) {
			rc := benchRedis(b)
			w := newBenchWorld(b, rc, venues, benchSymbols)
			tm, calc, spread := w.calculators(rc)
			ctx := context.Background()

			var rows int
			phase := map[string]time.Duration{}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				w.refresh(b)
				tm.set.Flush() // what the refresh and any earlier cycle measured
				tm.set.FlushCounts()
				b.StartTimer()

				if err := w.recompute(ctx, tm, calc, spread); err != nil {
					b.Fatal(err)
				}

				b.StopTimer()
				for _, m := range tm.set.Flush() {
					phase[m.Stage] += m.Max
				}
				for _, c := range tm.set.FlushCounts() {
					if c.Stage == "opportunity_writes" {
						rows += c.Total
					}
				}
				b.StartTimer()
			}
			b.StopTimer()

			if want := w.rows() * b.N; rows != want {
				b.Fatalf("the recompute wrote %d rows, want %d: the synthetic market is not paired as built", rows, want)
			}
			ms := func(stages ...string) float64 {
				var d time.Duration
				for _, s := range stages {
					d += phase[s]
				}
				return float64(d.Microseconds()) / 1000 / float64(b.N)
			}
			b.ReportMetric(float64(rows)/float64(b.N), "rows/op")
			b.ReportMetric(ms("funding_load", "spread_load"), "load_ms/op")
			b.ReportMetric(ms("funding_compute", "spread_compute"), "compute_ms/op")
			b.ReportMetric(ms("funding_write", "spread_write"), "write_ms/op")
		})
	}
}

// The bench's world is paired the way its numbers assume, so that a change to
// the calculators that stops pairing it fails here and not as a bench that is
// quietly cheaper.
func TestTheBenchWorldWritesOneRowPerPairAndStrategy(t *testing.T) {
	rc := benchRedis(t)
	w := newBenchWorld(t, rc, 4, 20)
	tm, calc, spread := w.calculators(rc)

	if err := w.recompute(context.Background(), tm, calc, spread); err != nil {
		t.Fatal(err)
	}

	rows := 0
	for _, c := range tm.set.FlushCounts() {
		if c.Stage == "opportunity_writes" {
			rows = c.Total
		}
	}
	if want := 20 * 6 * 2; rows != want || w.rows() != want {
		t.Fatalf("wrote %d rows, world says %d, want %d (20 symbols, 6 pairs, 2 strategies)", rows, w.rows(), want)
	}
	phases := map[string]bool{}
	for _, m := range tm.set.Flush() {
		phases[m.Stage] = true
	}
	for _, stage := range []string{"funding_load", "funding_compute", "funding_write", "spread_load", "spread_compute", "spread_write"} {
		if !phases[stage] {
			t.Errorf("no %s measured: the bench would report it as 0", stage)
		}
	}
}
