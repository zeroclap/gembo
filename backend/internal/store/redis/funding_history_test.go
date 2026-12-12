package redis

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const historySymbol = "BTC/USDT:USDT"

var historyNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// historySpan is a read from since through until that found a settlement at each
// of the given hours before historyNow, with the given rates.
func historySpan(since, until time.Time, settled ...any) domain.FundingHistorySpan {
	span := domain.FundingHistorySpan{
		ExchangeID: "bybit", Symbol: historySymbol,
		Since: since, Until: until, TrimBefore: since,
	}
	for i := 0; i < len(settled); i += 2 {
		span.Settlements = append(span.Settlements, domain.FundingSettlement{
			ExchangeID: "bybit", Symbol: historySymbol,
			SettledAt: historyNow.Add(-time.Duration(settled[i].(int)) * time.Hour),
			Rate:      decimal.RequireFromString(settled[i+1].(string)),
		})
	}
	return span
}

func storedHistory(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.FundingSettlements(context.Background(), "bybit", historySymbol, historyNow.Add(-1000*time.Hour), historyNow.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, historyNow.Sub(r.SettledAt).String()+" "+r.Rate.String())
	}
	return out
}

func coverageOf(t *testing.T, s *Store) (domain.FundingCoverage, bool) {
	t.Helper()
	got, err := s.FundingCoverage(context.Background(), "bybit", []string{historySymbol, "NONE/USDT:USDT"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["NONE/USDT:USDT"]; ok {
		t.Error("a contract that was never written has a coverage")
	}
	c, ok := got[historySymbol]
	return c, ok
}

// notices are the pub/sub messages of the history channel.
func notices(t *testing.T, s *Store) func() int {
	t.Helper()
	sub := s.client.Subscribe(context.Background(), rediskey.FundingHistoryPubSub("bybit"))
	t.Cleanup(func() { _ = sub.Close() })
	if _, err := sub.Receive(context.Background()); err != nil {
		t.Fatal(err)
	}
	ch := sub.Channel()
	return func() int {
		n := 0
		for {
			select {
			case m := <-ch:
				if m.Payload != historySymbol {
					t.Errorf("notice of %q", m.Payload)
				}
				n++
			case <-time.After(100 * time.Millisecond):
				return n
			}
		}
	}
}

func TestFundingHistoryWritesAreIdempotentAndTrimmed(t *testing.T) {
	s := New(testRedis(t))
	ctx := context.Background()
	told := notices(t, s)

	if _, ok := coverageOf(t, s); ok {
		t.Fatal("coverage before anything was written")
	}
	week := historyNow.Add(-168 * time.Hour)
	first := historySpan(week, historyNow, 16, "0.0001", 8, "0.0002", 0, "-0.0003")
	for range 2 {
		if err := s.SetFundingHistory(ctx, first); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"16h0m0s 0.0001", "8h0m0s 0.0002", "0s -0.0003"}
	if got := storedHistory(t, s); !slices.Equal(got, want) {
		t.Fatalf("stored %q, want %q", got, want)
	}
	if n := told(); n != 1 {
		t.Errorf("%d notices for one change written twice, want 1", n)
	}
	c, _ := coverageOf(t, s)
	if !c.From.Equal(week) || !c.Through.Equal(historyNow) || !c.NewestSettledAt.Equal(historyNow) || !c.ListedAt.IsZero() || c.LastError != "" {
		t.Errorf("coverage = %+v", c)
	}
	for _, key := range []string{rediskey.FundingHistory("bybit", historySymbol), rediskey.FundingHistoryCoverage("bybit", historySymbol)} {
		if ttl := s.client.TTL(ctx, key).Val(); ttl < 8*24*time.Hour {
			t.Errorf("%s expires in %s", key, ttl)
		}
	}

	// A corrected rate replaces the one at its time, and what has left the
	// window goes.
	later := historyNow.Add(time.Hour)
	second := historySpan(historyNow.Add(-10*time.Hour), later, 8, "0.0009", 0, "-0.0003")
	if err := s.SetFundingHistory(ctx, second); err != nil {
		t.Fatal(err)
	}
	want = []string{"8h0m0s 0.0009", "0s -0.0003"}
	if got := storedHistory(t, s); !slices.Equal(got, want) {
		t.Errorf("stored %q, want %q", got, want)
	}
	if n := told(); n != 1 {
		t.Errorf("%d notices for a corrected rate, want 1", n)
	}

	// A read that finds nothing keeps what is there: a gap in an answer is not
	// a payment taken back.
	if err := s.SetFundingHistory(ctx, historySpan(historyNow.Add(-10*time.Hour), later)); err != nil {
		t.Fatal(err)
	}
	if got := storedHistory(t, s); !slices.Equal(got, want) {
		t.Errorf("stored %q after an empty read, want %q", got, want)
	}
	if n := told(); n != 0 {
		t.Errorf("%d notices for nothing new", n)
	}
}

func TestFundingHistoryExtendsOnlyWithoutAGap(t *testing.T) {
	s := New(testRedis(t))
	ctx := context.Background()
	week := historyNow.Add(-168 * time.Hour)

	extend := func(span domain.FundingHistorySpan) bool {
		t.Helper()
		// A later span keeps what the window holds, not only what it read.
		span.TrimBefore = week
		ok, err := s.ExtendFundingHistory(ctx, span)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if extend(historySpan(historyNow.Add(-2*time.Hour), historyNow, 1, "0.1")) {
		t.Error("extended a coverage that does not exist")
	}
	if _, ok := coverageOf(t, s); ok || len(storedHistory(t, s)) != 0 {
		t.Error("a refused extension wrote something")
	}

	if err := s.SetFundingHistory(ctx, historySpan(week, historyNow.Add(-4*time.Hour), 8, "0.0001")); err != nil {
		t.Fatal(err)
	}
	// Three hours after where the coverage ends.
	if extend(historySpan(historyNow.Add(-time.Hour), historyNow, 0, "0.0002")) {
		t.Error("extended across a gap")
	}
	if c, _ := coverageOf(t, s); !c.Through.Equal(historyNow.Add(-4*time.Hour)) || len(storedHistory(t, s)) != 1 {
		t.Errorf("a gap was covered: %+v %v", c, storedHistory(t, s))
	}

	if !extend(historySpan(historyNow.Add(-5*time.Hour), historyNow, 0, "0.0002")) {
		t.Fatal("an overlapping span was refused")
	}
	c, _ := coverageOf(t, s)
	if !c.From.Equal(week) || !c.Through.Equal(historyNow) || !c.NewestSettledAt.Equal(historyNow) {
		t.Errorf("coverage = %+v", c)
	}
	if got := storedHistory(t, s); !slices.Equal(got, []string{"8h0m0s 0.0001", "0s 0.0002"}) {
		t.Errorf("stored %q", got)
	}
}

func TestFundingHistoryErrorKeepsTheCoverage(t *testing.T) {
	s := New(testRedis(t))
	ctx := context.Background()
	told := notices(t, s)
	at := historyNow.Add(time.Minute)

	// Before anything was read: an error and nothing else.
	if err := s.SetFundingHistoryError(ctx, "bybit", []string{historySymbol}, strings.Repeat("é", 400), at); err != nil {
		t.Fatal(err)
	}
	c, ok := coverageOf(t, s)
	if !ok || !c.Through.IsZero() || !c.LastErrorAt.Equal(at) || len(c.LastError) > maxHistoryError || c.LastError == "" {
		t.Errorf("coverage = %+v", c)
	}

	week := historyNow.Add(-168 * time.Hour)
	if err := s.SetFundingHistory(ctx, historySpan(week, historyNow)); err != nil {
		t.Fatal(err)
	}
	if c, _ := coverageOf(t, s); c.LastError != "" || !c.LastErrorAt.IsZero() {
		t.Errorf("a successful read left the error: %+v", c)
	}
	if n := told(); n != 1 {
		t.Errorf("%d notices for a first read, want 1", n)
	}
	if err := s.SetFundingHistoryError(ctx, "bybit", []string{historySymbol}, "refused", at); err != nil {
		t.Fatal(err)
	}
	if c, _ := coverageOf(t, s); c.LastError != "refused" || !c.Through.Equal(historyNow) || !c.From.Equal(week) {
		t.Errorf("coverage after an error = %+v", c)
	}
}

// writeOnDelete writes a contract's history just before its settlements are
// deleted, as a collector at work during a flush can.
type writeOnDelete struct{ write func(key string) }

func (writeOnDelete) DialHook(next goredis.DialHook) goredis.DialHook { return next }

func (w writeOnDelete) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		if args := cmd.Args(); cmd.Name() == "del" && len(args) == 2 {
			w.write(args[1].(string))
		}
		return next(ctx, cmd)
	}
}

func (writeOnDelete) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return next
}

func TestAFlushLeavesNoCoverageWithoutItsSettlements(t *testing.T) {
	client := testRedis(t)
	writer := New(client)
	flushing := goredis.NewClient(client.Options())
	t.Cleanup(func() { _ = flushing.Close() })
	ctx := context.Background()

	symbols := make([]string, 40)
	spanOf := map[string]domain.FundingHistorySpan{}
	for i := range symbols {
		symbols[i] = fmt.Sprintf("C%02d/USDT:USDT", i)
		span := historySpan(historyNow.Add(-time.Hour), historyNow, 0, "0.1")
		span.Symbol = symbols[i]
		if err := writer.SetFundingHistory(ctx, span); err != nil {
			t.Fatal(err)
		}
		spanOf[rediskey.FundingHistory("bybit", symbols[i])] = span
	}
	wrote := 0
	flushing.AddHook(writeOnDelete{func(key string) {
		if span, ok := spanOf[key]; ok {
			delete(spanOf, key)
			wrote++
			if err := writer.SetFundingHistory(ctx, span); err != nil {
				t.Error(err)
			}
		}
	}})

	if _, err := New(flushing).FlushAll(ctx); err != nil {
		t.Fatal(err)
	}
	if wrote != len(symbols) {
		t.Fatalf("%d writes during the flush, want %d", wrote, len(symbols))
	}
	coverage, err := writer.FundingCoverage(ctx, "bybit", symbols)
	if err != nil {
		t.Fatal(err)
	}
	for symbol := range coverage {
		if client.Exists(ctx, rediskey.FundingHistory("bybit", symbol)).Val() == 0 {
			t.Errorf("%s has a coverage and no settlements", symbol)
		}
	}
}

func TestFundingCoverageSaysAContractIsNewerThanTheWindow(t *testing.T) {
	s := New(testRedis(t))
	span := historySpan(historyNow.Add(-168*time.Hour), historyNow)
	span.ListedAt = historyNow.Add(-24 * time.Hour)
	if err := s.SetFundingHistory(context.Background(), span); err != nil {
		t.Fatal(err)
	}
	if c, _ := coverageOf(t, s); !c.ListedAt.Equal(span.ListedAt) || !c.NewestSettledAt.IsZero() {
		t.Errorf("coverage = %+v", c)
	}
	// Listed before the window: nothing to say.
	span.ListedAt = historyNow.Add(-1000 * time.Hour)
	if err := s.SetFundingHistory(context.Background(), span); err != nil {
		t.Fatal(err)
	}
	if c, _ := coverageOf(t, s); !c.ListedAt.IsZero() {
		t.Errorf("coverage = %+v", c)
	}
}

func TestFundingHistoryStatusExpiresAndAFlushDeletesAll(t *testing.T) {
	s := New(testRedis(t))
	ctx := context.Background()
	if got, err := s.FundingHistoryStatus(ctx, "bybit"); err != nil || got != nil {
		t.Fatalf("status before a report = %+v, %v", got, err)
	}
	status := domain.FundingHistoryStatus{
		ExchangeID: "bybit", Tracked: 3, Complete: 2, Pending: 1,
		NewestSettlementAt: historyNow, UpdatedAt: historyNow.Add(time.Second),
	}
	if err := s.SetFundingHistoryStatus(ctx, status); err != nil {
		t.Fatal(err)
	}
	got, err := s.FundingHistoryStatus(ctx, "bybit")
	if err != nil || got == nil || *got != status {
		t.Fatalf("status = %+v, %v", got, err)
	}
	if ttl := s.client.TTL(ctx, rediskey.FundingHistoryStatus("bybit")).Val(); ttl <= 0 || ttl > fundingStatusTTL {
		t.Errorf("the status expires in %s", ttl)
	}

	if err := s.SetFundingHistory(ctx, historySpan(historyNow.Add(-time.Hour), historyNow, 0, "0.1")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FlushAll(ctx); err != nil {
		t.Fatal(err)
	}
	if left := s.client.Keys(ctx, "gembo:*").Val(); len(left) != 0 {
		t.Errorf("a flush left %q", left)
	}
}
