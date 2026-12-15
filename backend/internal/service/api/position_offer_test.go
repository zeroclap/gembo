package api

// The offer of a create (issue #209): what the API stores of its own read and of
// what the client says it showed, and what the operator's bounds refuse.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

type offerCreate struct {
	code   int
	body   string
	errors *errorPayload
	offers *offerStore
	stored *domain.Position // nil when nothing was stored
}

// createAgainst posts the create of createWithOffers, with more added to its
// body, to a handler whose store lists arbs and fails the reads of the kinds
// given.
func createAgainst(t *testing.T, spread bool, more map[string]any, failing []domain.ArbitrageType, arbs ...domain.Arbitrage) offerCreate {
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

	body := map[string]any{
		"symbol":           sizedBTC,
		"long_exchange_id": "bybit", "long_credential_id": "cred-long",
		"short_exchange_id": "okx", "short_credential_id": "cred-short",
		"size_type": "quantity", "requested_size": "0.01",
	}
	if spread {
		body["target_spread_pct"] = "0.10"
	}
	for k, v := range more {
		body[k] = v
	}
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest("POST", "/v1/positions", strings.NewReader(string(b))))
	out := offerCreate{code: rec.Code, body: rec.Body.String(), offers: os}
	if rec.Code != http.StatusCreated {
		out.errors = decodeResponse(t, rec).Error
	}
	for _, p := range ps.positions {
		out.stored = p
	}
	return out
}

// echo is the offer field of a request whose client showed a.
func echo(a domain.Arbitrage) map[string]any {
	return map[string]any{"offer": map[string]any{"key": a.OfferKey, "version": a.Version, "shown": a}}
}

func merge(parts ...map[string]any) map[string]any {
	out := map[string]any{}
	for _, part := range parts {
		for k, v := range part {
			out[k] = v
		}
	}
	return out
}

func TestCreateStoresWhatWasShownOnlyWhenItsVersionDiffers(t *testing.T) {
	read := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.14", "0.0311", time.Second)
	shown := contractFundingOpp(sizedBTC, "bybit", "okx", "11.75", "10.94", "0.0311", 4*time.Second)

	t.Run("the same version", func(t *testing.T) {
		got := createAgainst(t, false, echo(read), nil, read)
		if got.code != http.StatusCreated {
			t.Fatalf("status %d: %s", got.code, got.body)
		}
		offer := storedOffer(t, got.stored)
		if offer.Version != read.Version || offer.Arbitrage == nil || offer.Shown != nil || offer.Drift != nil {
			t.Errorf("snapshot = %s, want the read offer alone", got.stored.Snapshot)
		}
	})

	t.Run("another version", func(t *testing.T) {
		got := createAgainst(t, false, echo(shown), nil, read)
		if got.code != http.StatusCreated {
			t.Fatalf("status %d: %s", got.code, got.body)
		}
		offer := storedOffer(t, got.stored)
		if offer.Version != read.Version || offer.Arbitrage == nil || !offer.Arbitrage.Funding.Fees.NetAPRAfterFees.Equal(dec("10.14")) {
			t.Errorf("snapshot = %s, want the offer the API read at the top", got.stored.Snapshot)
		}
		if offer.Shown == nil || offer.Shown.Version != shown.Version || offer.Shown.Key != read.OfferKey ||
			!offer.Shown.Arbitrage.Funding.Fees.NetAPRAfterFees.Equal(dec("10.94")) {
			t.Fatalf("snapshot = %s, want what the client showed beside it", got.stored.Snapshot)
		}
		d := offer.Drift
		if d == nil || !d.NetAPRDelta.Valid || !d.NetAPRDelta.Decimal.Equal(dec("-0.8")) || d.NetSpreadDelta.Valid {
			t.Fatalf("drift = %+v, want net APR -0.8", d)
		}
		if d.ShownAgeMs == nil || *d.ShownAgeMs < 4000 || d.ReadAgeMs == nil || *d.ReadAgeMs < 1000 || *d.ReadAgeMs >= *d.ShownAgeMs {
			t.Errorf("drift ages = %v shown, %v read", d.ShownAgeMs, d.ReadAgeMs)
		}
	})

	t.Run("a spread", func(t *testing.T) {
		read := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second)
		shown := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.36", "0.15", 2*time.Second)
		got := createAgainst(t, true, echo(shown), nil, read)
		if got.code != http.StatusCreated {
			t.Fatalf("status %d: %s", got.code, got.body)
		}
		d := storedOffer(t, got.stored).Drift
		if d == nil || d.NetAPRDelta.Valid || !d.NetSpreadDelta.Valid || !d.NetSpreadDelta.Decimal.Equal(dec("-0.05")) {
			t.Errorf("snapshot = %s, want net spread drift -0.05", got.stored.Snapshot)
		}
	})

	t.Run("a version with nothing shown", func(t *testing.T) {
		got := createAgainst(t, false, map[string]any{"offer": map[string]any{"key": read.OfferKey, "version": "v1:other"}}, nil, read)
		if offer := storedOffer(t, got.stored); offer.Shown != nil || offer.Drift != nil || offer.Version != read.Version {
			t.Errorf("snapshot = %s, want the read offer alone", got.stored.Snapshot)
		}
	})

	for name, tc := range map[string]struct {
		failing []domain.ArbitrageType
		arbs    []domain.Arbitrage
		absent  domain.OfferAbsence
	}{
		"gone":          {nil, nil, domain.OfferGone},
		"lookup failed": {[]domain.ArbitrageType{domain.ArbitrageTypeFunding}, []domain.Arbitrage{read}, domain.OfferLookupFailed},
	} {
		t.Run("shown, and "+name+" with no bound", func(t *testing.T) {
			got := createAgainst(t, false, echo(shown), tc.failing, tc.arbs...)
			if got.code != http.StatusCreated {
				t.Fatalf("status %d: %s", got.code, got.body)
			}
			offer := storedOffer(t, got.stored)
			if offer.Absent != tc.absent || offer.Arbitrage != nil || offer.Version != "" {
				t.Errorf("snapshot = %s, want absent %s", got.stored.Snapshot, tc.absent)
			}
			if offer.Shown == nil || offer.Drift == nil || offer.Drift.ShownAgeMs == nil || offer.Drift.ReadAgeMs != nil || offer.Drift.NetAPRDelta.Valid {
				t.Errorf("snapshot = %s, want what was shown, with its age alone", got.stored.Snapshot)
			}
		})
	}
}

// Each bound is held against what the API reads, whatever the client says it
// showed, and a refused create stores nothing.
func TestCreateRefusesWhatABoundDoesNotAllow(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", 2*time.Second)
	spread := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", 2*time.Second)
	undated := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	undated.Funding.Short.Quote.SourceTime = time.Time{}
	// What the client showed met the bound; what the API reads decides.
	better := contractFundingOpp(sizedBTC, "bybit", "okx", "60", "59", "0.0311", time.Second)

	const fundingFails, spreadFails = domain.ArbitrageTypeFunding, domain.ArbitrageTypeSpread
	for name, tc := range map[string]struct {
		spread  bool
		more    map[string]any
		failing []domain.ArbitrageType
		arbs    []domain.Arbitrage
		status  int    // 201 = created
		code    string // of the refusal
		field   string
		have    string
		want    string
	}{
		"net APR at the minimum":      {more: map[string]any{"min_net_apr": "10.74"}, arbs: []domain.Arbitrage{funding}, status: 201},
		"net APR over a negative one": {more: map[string]any{"min_net_apr": "-5"}, arbs: []domain.Arbitrage{funding}, status: 201},
		"net APR below": {
			more: map[string]any{"min_net_apr": "10.75"}, arbs: []domain.Arbitrage{funding},
			status: 409, code: "edge_below_minimum", field: "min_net_apr", have: "10.74", want: "10.75",
		},
		"net APR below, whatever was shown": {
			more: merge(echo(better), map[string]any{"min_net_apr": "20"}), arbs: []domain.Arbitrage{funding},
			status: 409, code: "edge_below_minimum", field: "min_net_apr", have: "10.74", want: "20",
		},
		"net spread at the minimum": {spread: true, more: map[string]any{"min_net_spread": "0.1"}, arbs: []domain.Arbitrage{spread}, status: 201},
		"net spread below": {
			spread: true, more: map[string]any{"min_net_spread": "0.11"}, arbs: []domain.Arbitrage{spread},
			status: 409, code: "edge_below_minimum", field: "min_net_spread", have: "0.1", want: "0.11",
		},
		"quotes young enough": {more: map[string]any{"max_offer_age_ms": 60000}, arbs: []domain.Arbitrage{funding}, status: 201},
		"quotes too old": {
			more: map[string]any{"max_offer_age_ms": 1000}, arbs: []domain.Arbitrage{funding},
			status: 409, code: "offer_stale", field: "max_offer_age_ms", want: "1000",
		},
		"a quote of no known age": {
			more: map[string]any{"max_offer_age_ms": 60000}, arbs: []domain.Arbitrage{undated},
			status: 409, code: "offer_stale", field: "max_offer_age_ms", want: "60000",
		},
		"gone, with a minimum": {more: map[string]any{"min_net_apr": "0"}, status: 409, code: "offer_gone"},
		"gone, with a maximum age": {
			more: map[string]any{"max_offer_age_ms": 1000}, status: 409, code: "offer_gone",
		},
		"only the opposite trade, with a minimum": {
			more: map[string]any{"min_net_apr": "0"}, status: 409, code: "offer_gone",
			arbs: []domain.Arbitrage{contractFundingOpp(sizedBTC, "okx", "bybit", "10.95", "10.74", "0.0311", time.Second)},
		},
		"a spread gone, with a minimum": {
			spread: true, more: map[string]any{"min_net_spread": "0"}, arbs: []domain.Arbitrage{funding},
			status: 409, code: "offer_gone",
		},
		"unreadable, with a minimum": {
			more: map[string]any{"min_net_apr": "0"}, failing: []domain.ArbitrageType{fundingFails}, arbs: []domain.Arbitrage{funding},
			status: 503, code: "offer_unavailable",
		},
		"a spread unreadable, with a maximum age": {
			spread: true, more: map[string]any{"max_offer_age_ms": 1000}, failing: []domain.ArbitrageType{spreadFails},
			status: 503, code: "offer_unavailable",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := createAgainst(t, tc.spread, tc.more, tc.failing, tc.arbs...)
			if got.code != tc.status {
				t.Fatalf("status %d, want %d: %s", got.code, tc.status, got.body)
			}
			if tc.status == http.StatusCreated {
				if got.stored == nil {
					t.Fatal("nothing was stored")
				}
				return
			}
			if got.stored != nil {
				t.Errorf("a refused create stored %s", got.stored.ID)
			}
			if got.errors == nil || got.errors.Code != tc.code || !strings.Contains(got.errors.Message, "nothing was stored") {
				t.Fatalf("error %+v, want %s", got.errors, tc.code)
			}
			if tc.field == "" {
				return
			}
			if len(got.errors.Details) != 1 {
				t.Fatalf("details = %+v, want one", got.errors.Details)
			}
			d := got.errors.Details[0]
			if d.Code != tc.code || d.Field != tc.field || d.Want != tc.want || (tc.have != "" && d.Have != tc.have) {
				t.Errorf("detail = %+v, want %s of %s, have %q want %q", d, tc.code, tc.field, tc.have, tc.want)
			}
		})
	}
}

// A request that does not hold together is refused before anything is read.
func TestCreateRefusesBoundsAndEchoesThatDoNotFit(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	other := contractFundingOpp(sizedBTC, "okx", "bybit", "10.95", "10.74", "0.0311", time.Second)
	spread := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second)
	huge := funding
	body := *funding.Funding
	for range 2000 {
		body.FullLoop.Payments = append(body.FullLoop.Payments, domain.LoopPayment{ExchangeID: "bybit"})
	}
	huge.Funding = &body
	offer := func(key, version string, shown any) map[string]any {
		return map[string]any{"offer": map[string]any{"key": key, "version": version, "shown": shown}}
	}

	for name, tc := range map[string]struct {
		spread bool
		more   map[string]any
		code   string
	}{
		"a net APR for a spread":             {true, map[string]any{"min_net_apr": "1"}, "invalid_min_edge"},
		"a net spread for funding":           {false, map[string]any{"min_net_spread": "1"}, "invalid_min_edge"},
		"an empty minimum":                   {false, map[string]any{"min_net_apr": ""}, "invalid_min_edge"},
		"a minimum in words":                 {true, map[string]any{"min_net_spread": "ten"}, "invalid_min_edge"},
		"no age at all":                      {false, map[string]any{"max_offer_age_ms": 0}, "invalid_max_offer_age"},
		"a negative age":                     {false, map[string]any{"max_offer_age_ms": -1}, "invalid_max_offer_age"},
		"an age that overflows":              {false, map[string]any{"max_offer_age_ms": int64(1) << 62}, "invalid_max_offer_age"},
		"an offer of another pair":           {false, echo(other), "invalid_offer"},
		"an offer of the other strategy":     {false, echo(spread), "invalid_offer"},
		"an offer without a version":         {false, offer(funding.OfferKey, "", funding), "invalid_offer"},
		"an offer with an endless version":   {false, offer(funding.OfferKey, strings.Repeat("v", 65), funding), "invalid_offer"},
		"a shown offer of another trade":     {false, offer(funding.OfferKey, funding.Version, other), "invalid_offer"},
		"a shown offer of no trade":          {false, offer(funding.OfferKey, funding.Version, map[string]any{}), "invalid_offer"},
		"a shown offer too large to keep":    {false, offer(funding.OfferKey, funding.Version, huge), "invalid_offer"},
		"a shown offer that is not an offer": {false, offer(funding.OfferKey, funding.Version, "text"), "invalid_body"},
	} {
		t.Run(name, func(t *testing.T) {
			got := createAgainst(t, tc.spread, tc.more, nil, funding, spread)
			if got.code != http.StatusBadRequest || got.errors == nil || got.errors.Code != tc.code {
				t.Fatalf("status %d error %+v, want 400 %s", got.code, got.errors, tc.code)
			}
			if got.stored != nil || len(got.offers.gets) != 0 {
				t.Errorf("stored %v after %d reads, want neither", got.stored, len(got.offers.gets))
			}
		})
	}
}
