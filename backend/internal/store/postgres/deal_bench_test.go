package postgres_test

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// A position write sits right before an order is sent, so an event written with
// it must cost little (issue #210, ROADMAP constraint 6): p50 and p95 of
// UpdatePosition with one event are to be within 1 ms of those without. The two
// are measured turn and turn about on one database, so that what else the
// machine does falls on both.

// updateLatencies times n updates of each kind and returns them sorted.
func updateLatencies(tb testing.TB, ps *pgstore.Store, p *domain.Position, n int) (plain, event []time.Duration) {
	tb.Helper()
	ctx := context.Background()
	timed := func(events ...domain.DealEvent) time.Duration {
		p.LongMarkPrice = p.LongMarkPrice.Add(decimal.NewFromInt(1)) // the row changes each time
		start := time.Now()
		if err := ps.UpdatePosition(ctx, p, events...); err != nil {
			tb.Fatal(err)
		}
		return time.Since(start)
	}
	for range n {
		plain = append(plain, timed())
		event = append(event, timed(dealEventFor(p, domain.EventStep)))
	}
	slices.Sort(plain)
	slices.Sort(event)
	return plain, event
}

func percentile(sorted []time.Duration, p int) time.Duration {
	return sorted[(len(sorted)-1)*p/100]
}

func benchFixture(tb testing.TB) (*pgstore.Store, *domain.Position) {
	tb.Helper()
	ctx := context.Background()
	ps, err := pgstore.New(ctx, startuptest.Database(tb))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(ps.Close)
	if err := ps.RunMigrations(); err != nil {
		tb.Fatal(err)
	}
	user := &domain.User{Email: "bench@example.test", PasswordHash: "unused"}
	if err := ps.CreateUser(ctx, user); err != nil {
		tb.Fatal(err)
	}
	p := &domain.Position{
		UserID: user.ID, Symbol: "BTC/USDT:USDT", Status: domain.PositionStatusOpening,
		SizeType: domain.SizeTypeQuantity, RequestedSize: decimal.NewFromInt(1),
		ArbitrageType: domain.ArbitrageTypeFunding, Snapshot: []byte(`{}`),
		LongExchangeID: "bybit", ShortExchangeID: "okx",
	}
	for _, leg := range []struct {
		venue string
		into  *string
	}{{"bybit", &p.LongCredentialID}, {"okx", &p.ShortCredentialID}} {
		c := &domain.ExchangeCredential{UserID: user.ID, ExchangeID: leg.venue, Title: leg.venue,
			APIKey: "test-key", APISecret: "test-secret"}
		if err := ps.CreateExchangeCredential(ctx, c); err != nil {
			tb.Fatal(err)
		}
		*leg.into = c.ID
	}
	if err := createPosition(ctx, ps, p); err != nil {
		tb.Fatal(err)
	}
	return ps, p
}

// The gate: run with GEMBO_BENCH_GATE=1, without the race detector, which slows
// the client. It fails only when three rounds in a row are over, so that one
// slow moment of a shared machine does not fail a build. Needs PostgreSQL
// (GEMBO_TEST_DATABASE_URL).
func TestUpdatePositionWithAnEventStaysFast(t *testing.T) {
	if os.Getenv("GEMBO_BENCH_GATE") == "" {
		t.Skip("set GEMBO_BENCH_GATE=1 to measure")
	}
	const limit, rounds, n = time.Millisecond, 3, 500
	ps, p := benchFixture(t)
	updateLatencies(t, ps, p, 50) // the pool and the plans
	var over int
	for round := range rounds {
		plain, event := updateLatencies(t, ps, p, n)
		p50 := percentile(event, 50) - percentile(plain, 50)
		p95 := percentile(event, 95) - percentile(plain, 95)
		t.Logf("round %d: plain p50 %v p95 %v; with one event p50 %v p95 %v; added p50 %v p95 %v", round+1,
			percentile(plain, 50), percentile(plain, 95), percentile(event, 50), percentile(event, 95), p50, p95)
		if p50 > limit || p95 > limit {
			over++
		}
	}
	if over == rounds {
		t.Errorf("UpdatePosition with one event was more than %v slower in %d rounds of %d", limit, over, rounds)
	}
}

// BenchmarkUpdatePosition reports the same figures. Needs PostgreSQL
// (GEMBO_TEST_DATABASE_URL).
func BenchmarkUpdatePosition(b *testing.B) {
	ps, p := benchFixture(b)
	plain, event := updateLatencies(b, ps, p, max(b.N, 200))
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	b.ReportMetric(ms(percentile(plain, 50)), "plain-p50-ms")
	b.ReportMetric(ms(percentile(plain, 95)), "plain-p95-ms")
	b.ReportMetric(ms(percentile(event, 50)), "event-p50-ms")
	b.ReportMetric(ms(percentile(event, 95)), "event-p95-ms")
}
