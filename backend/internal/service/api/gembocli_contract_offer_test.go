package api

// The offer of an open (issue #209), from the built CLI to the real handlers: a
// row named by its REF, the offer sent back, and the bounds held by the API
// against its own read. See gembocli_contract_test.go for why.

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// movedStore lists one set of opportunities and answers a keyed read from
// another: what the API reads at create is not what the CLI was shown.
type movedStore struct {
	*marketDataStore // what is listed
	read             *marketDataStore
}

func (s *movedStore) GetArbitrage(ctx context.Context, kind domain.ArbitrageType, symbol, a, b string) (*domain.Arbitrage, error) {
	return s.read.GetArbitrage(ctx, kind, symbol, a, b)
}

var refColumn = regexp.MustCompile(`REF ([0-9A-HJKMNP-TV-Z]{6})\n`)

func TestGemboCLIOpensByRefAndTheAPIHoldsTheBounds(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	spread := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second)
	worse := contractFundingOpp(sizedBTC, "bybit", "okx", "4.71", "4.5", "0.0311", time.Second)

	// gemboAt is the CLI against a handler that lists shown and reads now at
	// create.
	gemboAt := func(t *testing.T, shown, now []domain.Arbitrage) (func(...string) cliRun, *mockPositionStore) {
		h, ps := newGuardHandler(&fakeGuardStore{})
		st := h.store.(*mockStore)
		spreadBooks(st, 0)
		st.arbitrages = shown
		h.store = &movedStore{marketDataStore: &marketDataStore{mockStore: st}, read: &marketDataStore{mockStore: &mockStore{arbitrages: now}}}
		return gembo(t, h), ps
	}
	refOfRow := func(t *testing.T, cli func(...string) cliRun, kind string) string {
		t.Helper()
		r := cli("opportunities", kind)
		r.want(t, 0, "REF ")
		m := refColumn.FindStringSubmatch(r.stdout)
		if m == nil {
			t.Fatalf("no REF in:\n%s", r.stdout)
		}
		return m[1]
	}
	open := func(ref string, more ...string) []string {
		return append([]string{"positions", "open", ref, "-size", "0.5", "-yes"}, more...)
	}
	onlyPosition := func(t *testing.T, ps *mockPositionStore) *domain.Position {
		t.Helper()
		if n := storedPositions(ps); n != 1 {
			t.Fatalf("stored positions = %d, want 1", n)
		}
		ps.mu.Lock()
		defer ps.mu.Unlock()
		for _, p := range ps.positions {
			return p
		}
		return nil
	}

	for _, tc := range []struct {
		kind  string
		opp   domain.Arbitrage
		flags []string
	}{
		{"funding", funding, []string{"-min-net-apr", "10", "-max-offer-age", "1m"}},
		{"spread", spread, []string{"-target-spread", "0.1", "-min-net-spread", "0.05"}},
	} {
		t.Run("a "+tc.kind+" row by its REF, with the offer that was shown", func(t *testing.T) {
			cli, ps := gemboAt(t, []domain.Arbitrage{tc.opp}, []domain.Arbitrage{tc.opp})
			cli(open(refOfRow(t, cli, tc.kind), tc.flags...)...).want(t, 0, "Created position")
			p := onlyPosition(t, ps)
			offer := storedOffer(t, ps, p)
			if p.Symbol != sizedBTC || p.LongExchangeID != "bybit" || p.ShortExchangeID != "okx" {
				t.Errorf("position = %s long %s short %s", p.Symbol, p.LongExchangeID, p.ShortExchangeID)
			}
			// The version sent back is the one read, so nothing shown is kept.
			if offer.Key != tc.opp.OfferKey || offer.Version != tc.opp.Version || offer.Arbitrage == nil || offer.Shown != nil {
				t.Errorf("offer = %+v, want version %s alone", offer, tc.opp.Version)
			}
		})
	}

	t.Run("an offer that changed is kept beside what was read", func(t *testing.T) {
		cli, ps := gemboAt(t, []domain.Arbitrage{funding}, []domain.Arbitrage{worse})
		cli(open(refOfRow(t, cli, "funding"))...).want(t, 0, "Created position")
		offer := storedOffer(t, ps, onlyPosition(t, ps))
		if offer.Version != worse.Version || offer.Shown == nil || offer.Shown.Version != funding.Version ||
			offer.Drift == nil || !offer.Drift.NetAPRDelta.Decimal.Equal(dec("-6.24")) {
			t.Errorf("offer = %+v drift %+v, want the read one, the shown one and -6.24", offer, offer.Drift)
		}
	})

	// The CLI's own check passes on what it reads; the API's read decides.
	for name, tc := range map[string]struct {
		now   []domain.Arbitrage
		flags []string
		want  []string
	}{
		"an edge below the minimum": {
			[]domain.Arbitrage{worse}, []string{"-min-net-apr", "10"},
			[]string{"nothing was created", "edge_below_minimum", "the net APR after fees is 4.5%, below min_net_apr 10"},
		},
		"an offer that is gone": {
			nil, []string{"-min-net-apr", "10"},
			[]string{"nothing was created", "offer_gone"},
		},
		"quotes older than allowed": {
			[]domain.Arbitrage{funding}, []string{"-max-offer-age", "100ms"},
			[]string{"nothing was created", "offer_stale", "more than max_offer_age_ms 100"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli, ps := gemboAt(t, []domain.Arbitrage{funding}, tc.now)
			r := cli(open(refOfRow(t, cli, "funding"), tc.flags...)...)
			r.want(t, 1, tc.want...)
			if n := storedPositions(ps); n != 0 {
				t.Fatalf("stored positions = %d, want 0", n)
			}
		})
	}
}
