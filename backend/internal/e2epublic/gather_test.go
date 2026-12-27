package e2epublic

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func fastSpec() Spec {
	s := testSpec()
	s.Window = 1200 * time.Millisecond
	s.PollInterval = 25 * time.Millisecond
	return s
}

func run(t *testing.T, spec Spec, ms *miniStack, rd Reader, alive func() error) Report {
	t.Helper()
	if rd == nil {
		rd = ms.store
	}
	d := Gather(context.Background(), spec, ms.api, rd, alive)
	d.History = GatherHistory(context.Background(), spec, ms.history)
	d.Stored = GatherStoredHistory(context.Background(), spec, true, ms.api, ms.store, time.Second, alive)
	return Evaluate(spec, d)
}

// Every clean recording replayed through the real API handler passes every
// check, including the readback and the API's own quality flags.
func TestGatherPassesCleanRecording(t *testing.T) {
	for _, rec := range allRecordings(t) {
		t.Run(rec.name, func(t *testing.T) {
			spec := fastSpec()
			spec.Exchange, spec.Symbols = rec.exchange, SymbolsOf(rec.exchange)
			ms := startMiniStack(t, spec, copyFixtureDir(t, rec.dir))

			rep := run(t, spec, ms, nil, nil)

			if !rep.Passed() {
				t.Fatalf("clean recording must pass, got %+v", rep.Violations)
			}
			for _, te := range rep.Tickers {
				if te.Valid < spec.MinTickers {
					t.Errorf("%s: %d valid observations, want >= %d", te.Symbol, te.Valid, spec.MinTickers)
				}
			}
			want := 2 // the two required symbols
			if rec.exchange == "binance" {
				want = 3 // and every contract at once
			}
			if len(rep.History) != want {
				t.Errorf("history results = %d, want %d", len(rep.History), want)
			}
			if len(rep.Stored) != 2 || !rep.Stored[0].OK || rep.Stored[0].Settlements == 0 {
				t.Errorf("stored history = %+v, want both required symbols", rep.Stored)
			}
			if len(rep.Readback) != 6 {
				t.Errorf("readback results = %d, want 3 kinds x 2 symbols", len(rep.Readback))
			}
			if rep.Totals.Markets != 2 || rep.Totals.FundingKnown != 2 {
				t.Errorf("totals = %+v, want 2 markets and 2 known funding rows", rep.Totals)
			}
		})
	}
}

// Each doctored recording must fail, and fail for the reason it was doctored,
// for every venue that has a recording.
func TestGatherFailsDoctoredRecordings(t *testing.T) {
	for _, rec := range allRecordings(t) {
		for _, sc := range scenarios {
			if !sc.appliesTo(rec.exchange) {
				continue
			}
			t.Run(rec.name+"/"+sc.name, func(t *testing.T) {
				t.Parallel()
				spec := fastSpec()
				spec.Exchange, spec.Symbols = rec.exchange, SymbolsOf(rec.exchange)
				dir := copyFixtureDir(t, rec.dir)
				sc.doctor(t, dir)
				ms := startMiniStack(t, spec, dir)

				rep := run(t, spec, ms, nil, nil)

				if rep.Passed() {
					t.Fatal("doctored recording must fail")
				}
				if !hasKind(rep.Violations, sc.wantKind) {
					t.Fatalf("want a %q violation, got %v", sc.wantKind, kinds(rep.Violations))
				}
			})
		}
	}
}

// A feed that stops mid-window is reported stale rather than passing on the
// quotes it served before it died.
func TestGatherFailsWhenFeedStops(t *testing.T) {
	// Replayed ETH quotes are ~390 ms old by construction (recorded that much
	// before BTC), so the limit sits well above that: a live feed passes with
	// margin, and a frozen one crosses the limit ~410 ms after it stops.
	spec := fastSpec()
	spec.Window = 1800 * time.Millisecond
	spec.MaxTickerAge = 800 * time.Millisecond
	ms := startMiniStack(t, spec, copyBaseFixtures(t))
	time.AfterFunc(500*time.Millisecond, ms.stopFeed)

	rep := run(t, spec, ms, nil, nil)

	if rep.Passed() || !hasKind(rep.Violations, KindStale) {
		t.Fatalf("a frozen feed must be reported stale, got %v", kinds(rep.Violations))
	}
	for _, te := range rep.Tickers {
		if te.Valid < spec.MinTickers {
			t.Errorf("%s: only %d valid observations before the feed died; the test needs the feed to run first", te.Symbol, te.Valid)
		}
	}
}

// Divergence between what the collector stored and what the API serves is
// caught by the readback.
func TestGatherDetectsStoreAPIDivergence(t *testing.T) {
	spec := fastSpec()
	ms := startMiniStack(t, spec, copyBaseFixtures(t))

	rep := run(t, spec, ms, skewedReader{ms.store}, nil)

	if rep.Passed() {
		t.Fatal("API/store divergence must fail")
	}
	if !hasKind(rep.Violations, KindReadbackMismatch) {
		t.Fatalf("want %s, got %v", KindReadbackMismatch, kinds(rep.Violations))
	}
	var sawTicker bool
	for _, rb := range rep.Readback {
		if rb.Kind == "ticker" && !rb.Equal {
			sawTicker = true
			if rb.Attempts != readbackAttempts {
				t.Errorf("attempts = %d, want %d before giving up", rb.Attempts, readbackAttempts)
			}
			if len(rb.Diff) == 0 || !strings.Contains(strings.Join(rb.Diff, ";"), "bid") {
				t.Errorf("diff = %v, want it to name the bid field", rb.Diff)
			}
		}
	}
	if !sawTicker {
		t.Fatal("no ticker readback mismatch recorded")
	}
}

// skewedReader reports a bid one unit off from what is really stored.
type skewedReader struct{ Reader }

func (s skewedReader) GetTicker(ctx context.Context, ex, sym string) (*domain.Ticker, error) {
	tk, err := s.Reader.GetTicker(ctx, ex, sym)
	if tk != nil {
		tk.Bid = tk.Bid.Add(decimal.NewFromInt(1))
	}
	return tk, err
}

// If a process under test dies, gathering stops at once and says why.
func TestGatherStopsWhenProcessDies(t *testing.T) {
	spec := fastSpec()
	spec.Window = 30 * time.Second // would hang the test if the death were ignored
	ms := startMiniStack(t, spec, copyBaseFixtures(t))

	calls := 0
	alive := func() error {
		calls++
		if calls > 3 {
			return errors.New("market-data-collector exited: status 1")
		}
		return nil
	}
	start := time.Now()
	rep := run(t, spec, ms, nil, alive)

	if time.Since(start) > 5*time.Second {
		t.Fatalf("gathering ran %s after the process died", time.Since(start))
	}
	if rep.Passed() || !hasKind(rep.Violations, KindProcessExited) {
		t.Fatalf("want %s, got %v", KindProcessExited, kinds(rep.Violations))
	}
}

// A bad token is a loud failure, not an empty-but-passing run.
func TestGatherReportsAPIErrors(t *testing.T) {
	spec := fastSpec()
	ms := startMiniStack(t, spec, copyBaseFixtures(t))
	badToken, err := MintToken("some-other-secret", time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ms.api = NewAPIClient(ms.url, badToken)

	rep := run(t, spec, ms, nil, nil)

	if rep.Passed() || !hasKind(rep.Violations, KindAPIError) {
		t.Fatalf("want %s, got %v", KindAPIError, kinds(rep.Violations))
	}
}

func TestGatherHonoursContextCancel(t *testing.T) {
	spec := fastSpec()
	spec.Window = time.Minute
	ms := startMiniStack(t, spec, copyBaseFixtures(t))
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	Gather(ctx, spec, ms.api, ms.store, nil)

	if time.Since(start) > 5*time.Second {
		t.Fatalf("Gather ignored cancellation for %s", time.Since(start))
	}
}

func TestCompare(t *testing.T) {
	type row struct {
		A string `json:"a"`
		B int    `json:"b"`
	}
	ctx := context.Background()
	val := func(r row) func() (row, error) { return func() (row, error) { return r, nil } }
	stored := func(r *row) func() (*row, error) { return func() (*row, error) { return r, nil } }
	same, other := row{"x", 1}, row{"x", 2}

	t.Run("equal", func(t *testing.T) {
		if r := compare(ctx, "k", "S", val(same), stored(&same)); !r.Equal || r.Attempts != 1 {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("equal to the store value read after the API", func(t *testing.T) {
		reads := 0
		fetchStore := func() (*row, error) {
			reads++
			if reads == 1 {
				return &other, nil // stale at first read; updated before the API answered
			}
			return &same, nil
		}
		if r := compare(ctx, "k", "S", val(same), fetchStore); !r.Equal || r.Attempts != 1 {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("differs", func(t *testing.T) {
		r := compare(ctx, "k", "S", val(same), stored(&other))
		if r.Equal || r.Attempts != readbackAttempts || len(r.Diff) != 1 || !strings.HasPrefix(r.Diff[0], "b:") {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("store has no row", func(t *testing.T) {
		r := compare(ctx, "k", "S", val(same), stored(nil))
		if r.Equal || len(r.Diff) == 0 {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("API has no row but store does", func(t *testing.T) {
		notFound := func() (row, error) { return row{}, ErrNotFound }
		r := compare(ctx, "k", "S", notFound, stored(&same))
		if r.Equal || r.Err != "" || len(r.Diff) == 0 {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("absent from both is unavailable", func(t *testing.T) {
		notFound := func() (row, error) { return row{}, ErrNotFound }
		r := compare(ctx, "k", "S", notFound, stored(nil))
		if r.Err == "" || r.Attempts != 1 {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("API failure is unavailable", func(t *testing.T) {
		boom := func() (row, error) { return row{}, errors.New("boom") }
		if r := compare(ctx, "k", "S", boom, stored(&same)); !strings.Contains(r.Err, "boom") {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("store failure is unavailable", func(t *testing.T) {
		bad := func() (*row, error) { return nil, errors.New("redis down") }
		if r := compare(ctx, "k", "S", val(same), bad); !strings.Contains(r.Err, "redis down") {
			t.Fatalf("got %+v", r)
		}
	})
}

func TestJSONDiffNamesTheFields(t *testing.T) {
	a := domain.Ticker{Symbol: "X", Bid: decimal.NewFromInt(1), Ask: decimal.NewFromInt(2)}
	b := a
	b.Ask = decimal.NewFromInt(3)

	d := jsonDiff(a, b)

	if len(d) != 1 || !strings.HasPrefix(d[0], "ask:") {
		t.Fatalf("diff = %v, want exactly the ask field", d)
	}
	if len(jsonDiff(a, a)) != 0 {
		t.Fatal("identical values must not differ")
	}
}
