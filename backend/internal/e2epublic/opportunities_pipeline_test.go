package e2epublic

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	serviceapi "github.com/zeroclap/gembo/internal/service/api"
)

// miniFleet is the in-process stand-in for a run of several venues (issue #238):
// each venue's recording replays into one store the way market-data-collector
// feeds Redis, the real calculators recompute from it the way arbitrage-worker
// does, and the real API handler serves what they store over HTTP. Nothing in
// it is a process, so it runs with `go test`.
type miniFleet struct {
	api   *APIClient
	store *memStore
}

// fleetSpec is the spec these tests run: the window is short, since replay
// emits every 20 ms and the calculators run every 100 ms.
func fleetSpec(exchanges []string) OpportunitySpec {
	s := DefaultOpportunitySpec(exchanges)
	s.Window, s.PollInterval = 1500*time.Millisecond, 100*time.Millisecond
	// The replay of this fleet does not move a quote, so there are no changes to
	// follow.
	s.MaxQuoteLag = 0
	return s
}

// startMiniFleet replays dirs, one recording for each of spec's exchanges. wrap,
// if set, stands between the API handler and the client, as a proxy would.
func startMiniFleet(t *testing.T, spec OpportunitySpec, dirs map[string]string, wrap func(http.Handler) http.Handler) *miniFleet {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	st := newMemStore()
	reg := base.NewRegistry()
	for _, id := range spec.Exchanges {
		ex, err := replay.New(logger, id, dirs[id],
			replay.WithTickerInterval(20*time.Millisecond), replay.WithFundingInterval(200*time.Millisecond))
		if err != nil {
			t.Fatalf("replay.New %s: %v", id, err)
		}
		reg.Register(ex)

		markets, err := ex.Markets(ctx)
		if err != nil {
			t.Fatalf("replay markets %s: %v", id, err)
		}
		var symbols []string
		for _, m := range markets {
			_ = st.SetMarket(ctx, m)
			symbols = append(symbols, m.Symbol)
		}
		tickers, err := ex.Tickers(ctx, symbols)
		if err != nil {
			t.Fatalf("replay tickers %s: %v", id, err)
		}
		funding, err := ex.FundingRates(ctx)
		if err != nil {
			t.Fatalf("replay funding %s: %v", id, err)
		}
		go func() {
			for tk := range tickers {
				_ = st.SetTicker(ctx, tk)
			}
		}()
		go func() {
			for f := range funding {
				_ = st.SetFundingRate(ctx, f)
			}
		}()
	}

	policy := arbitrage.WithQualityPolicy(spec.Policy())
	calc := arbitrage.NewCalculator(st, logger, policy)
	spreadCalc := arbitrage.NewSpreadCalculator(st, logger, policy)
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				_ = calc.Recompute(ctx, spec.Exchanges)
				_ = spreadCalc.Recompute(ctx, spec.Exchanges)
			}
		}
	}()

	var handler http.Handler = serviceapi.NewHandler(reg, st,
		serviceapi.WithJWTSecret(testSecret),
		serviceapi.WithTokenTTL(time.Hour),
		serviceapi.WithTokenDenylist(&memDenylist{}),
		serviceapi.WithQualityPolicy(spec.Policy()))
	if wrap != nil {
		handler = wrap(handler)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	token, err := MintToken(testSecret, time.Hour, time.Now())
	if err != nil {
		t.Fatalf("MintToken: %v", err)
	}
	return &miniFleet{api: NewAPIClient(srv.URL, token), store: st}
}

// run observes the fleet for the spec's window and judges what it served.
func (f *miniFleet) run(spec OpportunitySpec) OpportunityReport {
	return EvaluateOpportunities(spec, GatherOpportunities(context.Background(), spec, f.api, nil))
}

// recordedVenues are the venues with a committed recording that can pair with
// each other, which the fleet replays together: each from a copy of its own.
func recordedVenues(t *testing.T) (ids []string, dirs map[string]string) {
	t.Helper()
	dirs = map[string]string{}
	for _, rec := range committedRecordings(t) {
		if !Pairable(rec.exchange) {
			continue
		}
		ids = append(ids, rec.exchange)
		dirs[rec.exchange] = copyFixtureDir(t, rec.dir)
	}
	if len(ids) < 2 {
		t.Fatalf("opportunities pair venues, and only %v has a recording", ids)
	}
	return ids, dirs
}

func TestOpportunitiesOfEveryRecordingPass(t *testing.T) {
	ids, dirs := recordedVenues(t)
	spec := fleetSpec(ids)

	rep := startMiniFleet(t, spec, dirs, nil).run(spec)

	if !rep.Passed() {
		t.Fatalf("the committed recordings must make passing opportunities: %v", rep.Violations)
	}
	want := len(spec.expectedOpportunities())
	if rep.Rows < want {
		t.Errorf("%d rows read, want at least the %d every pair of %v gives", rep.Rows, want, ids)
	}
	for _, ev := range rep.Evidence {
		if ev.Served != ev.Expected || !ev.MinRT.Valid || !ev.MaxRT.Valid || ev.MaxRT.Decimal.IsPositive() {
			t.Errorf("%+v: want every pair, with a book round trip that is not above zero", ev)
		}
	}
}

// Several venues are several recordings: doctoring one venue's must take away
// that venue's pairs and no other, which it could not if every venue replayed
// the same directory.
func TestADoctoredRecordingTakesAwayItsVenuesPairs(t *testing.T) {
	ids, clean := recordedVenues(t)
	// What each doctoring does to the worker's input: which symbols lose their
	// pairs, and of which kinds (the funding calculator needs a known interval,
	// which the spread one does not).
	doctoring := []struct {
		scenario string
		symbols  []string
		kinds    []domain.ArbitrageType
	}{
		{"stale-feed", []string{btc, eth}, opportunityKinds},
		{"zero-bid", []string{btc}, opportunityKinds},
		{"missing-btc", []string{btc}, opportunityKinds},
		{"unknown-funding-interval", []string{btc}, []domain.ArbitrageType{domain.ArbitrageTypeFunding}},
	}
	for _, victim := range ids {
		for _, d := range doctoring {
			t.Run(victim+"/"+d.scenario, func(t *testing.T) {
				t.Parallel()
				dirs := map[string]string{}
				for id, dir := range clean {
					dirs[id] = copyFixtureDir(t, dir)
				}
				doctored := false
				for _, sc := range scenarios {
					if sc.name == d.scenario {
						sc.doctor(t, dirs[victim])
						doctored = true
					}
				}
				if !doctored {
					t.Fatalf("no scenario %q", d.scenario)
				}
				spec := fleetSpec(ids)

				rep := startMiniFleet(t, spec, dirs, nil).run(spec)

				if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindOpportunityMissing}) {
					t.Fatalf("kinds = %v, want only %s: %v", got, KindOpportunityMissing, rep.Violations)
				}
				if len(rep.Violations) != len(d.symbols) {
					t.Fatalf("%d violations, want one for each of %v: %v", len(rep.Violations), d.symbols, rep.Violations)
				}
				for _, v := range rep.Violations {
					if !slices.Contains(d.symbols, v.Symbol) {
						t.Errorf("%+v: %s was not doctored", v, v.Symbol)
					}
					if !strings.Contains(v.Detail, victim) {
						t.Errorf("%+v does not name %s, the venue that was doctored", v, victim)
					}
					// The doctored venue's pairs, with every other venue, for each
					// kind that went: no other venue's, which is what separate
					// recordings are for.
					if want := (len(ids) - 1) * len(d.kinds); v.Count != want {
						t.Errorf("%+v: %d pairs missing, want %d", v, v.Count, want)
					}
				}
			})
		}
	}
}

// editReplies is a proxy in front of the API that edits each opportunity it
// serves, as a wrong figure would arrive: the test sees the real handler's
// reply, changed on the way, so what is judged is what a client reads.
func editReplies(edit func(row map[string]any)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/v1/arbitrage/") {
				next.ServeHTTP(w, r)
				return
			}
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			var env map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if rows, ok := env["data"].([]any); ok {
				for _, row := range rows {
					edit(row.(map[string]any))
				}
			}
			body, _ := json.Marshal(env)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rec.Code)
			_, _ = w.Write(body)
		})
	}
}

// body returns the part of a row that holds its figures, whichever its kind,
// and the name of its exit spread.
func body(row map[string]any) (figures map[string]any, exit string) {
	if f, ok := row["funding"].(map[string]any); ok {
		return f, "exit_spread"
	}
	return row["spread"].(map[string]any), "exit_spread_pct"
}

// A figure that is wrong where a client reads it fails the run for that figure,
// on the rows of both kinds. The values are changed after the real handler wrote
// them, which is the one place a fixture cannot reach.
func TestAWrongFigureOnTheWayFailsTheRun(t *testing.T) {
	ids, dirs := recordedVenues(t)
	tests := []struct {
		name string
		edit func(figures map[string]any, exit string)
		want []string
	}{
		{"an exit spread below the entry spread", func(f map[string]any, exit string) { f[exit] = "-1" },
			[]string{KindExitNotWider, KindExitSpread, KindBookRT}},
		{"an exit spread that was not served", func(f map[string]any, exit string) { f[exit] = nil },
			[]string{KindExitSpreadMissing}},
		{"a book round trip that was not served", func(f map[string]any, _ string) { f["book_round_trip_pct"] = nil },
			[]string{KindBookRTMissing}},
		{"a book round trip above zero", func(f map[string]any, _ string) { f["book_round_trip_pct"] = "0.5" },
			[]string{KindBookRT}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spec := fleetSpec(ids)
			wrap := editReplies(func(row map[string]any) { tt.edit(body(row)) })

			rep := startMiniFleet(t, spec, dirs, wrap).run(spec)

			want := slices.Clone(tt.want)
			slices.Sort(want)
			if got := kindsOf(rep.Violations); !slices.Equal(got, want) {
				t.Fatalf("kinds = %v, want %v: %v", got, want, rep.Violations)
			}
			for _, ev := range rep.Evidence {
				if ev.OK {
					t.Errorf("%s %s was edited on every row and cannot be ok", ev.Symbol, ev.Kind)
				}
			}
		})
	}
}

// A leg that no venue would quote, served by a proxy as the worker would never
// make it, fails with its own kind and does not take the rebuilt spreads with it.
func TestACrossedLegOnTheWayFailsTheRun(t *testing.T) {
	ids, dirs := recordedVenues(t)
	spec := fleetSpec(ids)
	wrap := editReplies(func(row map[string]any) {
		f, _ := body(row)
		if long, ok := f["long"].(map[string]any); ok {
			long["bid"] = "1000000000"
		} else {
			f["buy_bid"] = "1000000000"
		}
	})

	rep := startMiniFleet(t, spec, dirs, wrap).run(spec)

	if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindOpportunityQuote}) {
		t.Fatalf("kinds = %v, want only %s: %v", got, KindOpportunityQuote, rep.Violations)
	}
}

// The lists are read by pages as `gembo` reads them, so that a list of any size
// can be read: the pages together are the list.
func TestOpportunitiesAreReadByPages(t *testing.T) {
	ids, dirs := recordedVenues(t)
	spec := fleetSpec(ids)
	fleet := startMiniFleet(t, spec, dirs, nil)
	rep := fleet.run(spec) // lets the calculators store everything
	if !rep.Passed() {
		t.Fatalf("violations: %v", rep.Violations)
	}
	ctx := context.Background()

	whole, err := fleet.api.Opportunities(ctx, "funding", "")
	if err != nil {
		t.Fatal(err)
	}
	fleet.api.pageSize = 5
	paged, err := fleet.api.Opportunities(ctx, "funding", "")
	if err != nil {
		t.Fatal(err)
	}

	if len(paged) != len(whole) || len(paged) <= 5 {
		t.Fatalf("%d rows by pages of 5, %d whole: want the same, and more than one page", len(paged), len(whole))
	}
	seen := map[opportunityKey]bool{}
	for _, op := range paged {
		if seen[keyOf(op)] {
			t.Errorf("%s was served on two pages", keyOf(op))
		}
		seen[keyOf(op)] = true
	}
	one, err := fleet.api.Opportunities(ctx, "spread", btc)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range one {
		if op.Symbol != btc {
			t.Errorf("%s: a read of %s gave another symbol", keyOf(op), btc)
		}
	}
	if len(one) != len(spec.expectedOpportunities())/len(spec.Symbols)/len(opportunityKinds) {
		t.Errorf("%d spread rows of %s, want one for each pair", len(one), btc)
	}
}
