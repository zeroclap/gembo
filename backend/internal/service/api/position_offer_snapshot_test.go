package api

// What the deal of a new position keeps of the opportunity it was opened on
// (issues #207 and #209): the one of its own strategy and direction, read once by
// its key, typed, and never empty.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// offerStore serves a test's opportunities as the Redis store does, and records
// how a create asks for them. A kind in failing answers its keyed read with an
// error.
type offerStore struct {
	*marketDataStore

	mu      sync.Mutex
	failing map[domain.ArbitrageType]bool
	gets    []domain.ArbitrageType // the kind of each keyed read, in order
	lists   int
}

func (s *offerStore) GetArbitrage(ctx context.Context, kind domain.ArbitrageType, symbol, a, b string) (*domain.Arbitrage, error) {
	s.mu.Lock()
	s.gets = append(s.gets, kind)
	fail := s.failing[kind]
	s.mu.Unlock()
	if fail {
		return nil, errors.New("redis: connection refused")
	}
	return s.marketDataStore.GetArbitrage(ctx, kind, symbol, a, b)
}

func (s *offerStore) ListArbitrage(ctx context.Context, q store.ArbitrageQuery) (store.ArbitragePage, error) {
	s.mu.Lock()
	s.lists++
	s.mu.Unlock()
	return s.marketDataStore.ListArbitrage(ctx, q)
}

// createWithOffers posts a create of bybit (long) and okx (short) for 0.01 BTC to
// a handler whose store lists arbs, and returns what the store was asked for and
// what the position's deal kept. A spread create is one that names a target.
func createWithOffers(t *testing.T, spread bool, failing []domain.ArbitrageType, arbs ...domain.Arbitrage) (*offerStore, domain.OfferRecord) {
	t.Helper()
	ps := newMockPositionStore()
	st := newSizedStore(sizedBTC, "60000",
		bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
	spreadBooks(st, 0)
	st.arbitrages = arbs
	os := &offerStore{marketDataStore: &marketDataStore{mockStore: st}, failing: map[domain.ArbitrageType]bool{}}
	for _, kind := range failing {
		os.failing[kind] = true
	}
	h := newTestHandler(ps, st)
	h.store = os

	extra := ""
	if spread {
		extra = `,"target_spread_pct":"0.10","stop_loss_spread_pct":"1.00"`
	}
	body := `{"symbol":"` + sizedBTC + `",
		"long_exchange_id":"bybit","long_credential_id":"cred-long",
		"short_exchange_id":"okx","short_credential_id":"cred-short",
		"size_type":"quantity","requested_size":"0.01"` + extra + `}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest("POST", "/v1/positions", strings.NewReader(body)))
	if rec.Code != http.StatusCreated || storedPositions(ps) != 1 {
		t.Fatalf("status %d, %d positions: %s", rec.Code, storedPositions(ps), rec.Body.String())
	}
	var created *domain.Position
	for _, p := range ps.positions {
		created = p
	}
	return os, storedOffer(t, ps, created)
}

func TestCreateKeepsTheOfferOfItsOwnStrategyAndDirection(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	spread := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second)
	fundingBack := contractFundingOpp(sizedBTC, "okx", "bybit", "10.95", "10.74", "0.0311", time.Second)
	spreadBack := contractSpreadOpp(sizedBTC, "okx", "bybit", "0.31", "0.1", time.Second)

	const (
		gone   = domain.OfferGone
		failed = domain.OfferLookupFailed
	)
	for name, tc := range map[string]struct {
		spread  bool
		failing []domain.ArbitrageType
		arbs    []domain.Arbitrage
		want    domain.OfferAbsence // "" = the opportunity of the position's own strategy
	}{
		"funding, listed":                      {false, nil, []domain.Arbitrage{funding, spread}, ""},
		"funding, not listed":                  {false, nil, nil, gone},
		"funding, only the opposite trade":     {false, nil, []domain.Arbitrage{fundingBack}, gone},
		"funding, only a spread is listed":     {false, nil, []domain.Arbitrage{spread}, gone},
		"funding, the read fails":              {false, []domain.ArbitrageType{domain.ArbitrageTypeFunding}, []domain.Arbitrage{funding}, failed},
		"funding, only a spread read fails":    {false, []domain.ArbitrageType{domain.ArbitrageTypeSpread}, []domain.Arbitrage{funding}, ""},
		"spread, listed":                       {true, nil, []domain.Arbitrage{funding, spread}, ""},
		"spread, not listed":                   {true, nil, nil, gone},
		"spread, only the opposite trade":      {true, nil, []domain.Arbitrage{spreadBack}, gone},
		"spread, only a funding offer listed":  {true, nil, []domain.Arbitrage{funding}, gone},
		"spread, the read fails":               {true, []domain.ArbitrageType{domain.ArbitrageTypeSpread}, []domain.Arbitrage{funding}, failed},
		"spread, only a funding read fails":    {true, []domain.ArbitrageType{domain.ArbitrageTypeFunding}, []domain.Arbitrage{spread}, ""},
		"spread, the read fails, none listed":  {true, []domain.ArbitrageType{domain.ArbitrageTypeSpread}, nil, failed},
		"funding, the read fails, none listed": {false, []domain.ArbitrageType{domain.ArbitrageTypeFunding}, nil, failed},
	} {
		t.Run(name, func(t *testing.T) {
			os, offer := createWithOffers(t, tc.spread, tc.failing, tc.arbs...)
			kind := domain.ArbitrageTypeFunding
			if tc.spread {
				kind = domain.ArbitrageTypeSpread
			}

			// One keyed read of the position's own kind, and no scan of them all.
			if len(os.gets) != 1 || os.gets[0] != kind || os.lists != 0 {
				t.Errorf("keyed reads %v, scans %d; want one keyed read of %s and no scan", os.gets, os.lists, kind)
			}

			if want := domain.OpportunityKey(kind, sizedBTC, "bybit", "okx"); offer.Schema != domain.OfferSchemaV1 || offer.Key != want || offer.ReadAt.IsZero() {
				t.Errorf("offer = %+v, want schema 1 of %s, with when it was read", offer.Offer, want)
			}
			if tc.want != "" {
				if offer.Absent != tc.want || offer.Arbitrage != nil {
					t.Fatalf("offer = %+v, want absent %s", offer.Offer, tc.want)
				}
				return
			}
			got := offer.Arbitrage
			if got == nil || got.Type != kind || offer.Absent != "" {
				t.Fatalf("offer = %+v, want the %s opportunity", offer.Offer, kind)
			}
			if long, short := got.Direction(); long != "bybit" || short != "okx" {
				t.Errorf("the offer is of %s long, %s short; want bybit long, okx short", long, short)
			}
		})
	}
}

// A spread position was handed the funding opportunity of its pair when the
// spread read failed. Whatever the store does, it must not be read for one.
func TestSpreadCreateNeverReadsOrStoresAFundingOffer(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	for name, failing := range map[string][]domain.ArbitrageType{
		"the read works": nil,
		"the read fails": {domain.ArbitrageTypeSpread},
	} {
		t.Run(name, func(t *testing.T) {
			os, offer := createWithOffers(t, true, failing, funding)
			for _, kind := range os.gets {
				if kind == domain.ArbitrageTypeFunding {
					t.Errorf("a spread create read a funding offer: %v", os.gets)
				}
			}
			if got := offer.Arbitrage; got != nil && got.Funding != nil {
				t.Errorf("a spread position kept a funding offer: %+v", got)
			}
		})
	}
}

// storedOffer is what the deal of a created position keeps of its offer.
func storedOffer(t *testing.T, ps *mockPositionStore, p *domain.Position) domain.OfferRecord {
	t.Helper()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	d := ps.deals[p.DealID]
	if d == nil {
		t.Fatalf("position %s has no deal", p.ID)
	}
	return domain.OfferRecord{Offer: d.OfferAtCreate, Shown: d.OfferShown, Drift: d.OfferDrift}
}
