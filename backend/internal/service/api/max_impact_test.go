package api

// These tests are for issue #177: a position with a max impact is refused at
// create when a book is over it or cannot be checked, the preflight says the
// same, and nothing is stored.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/marketapi/books"
)

// limitHandler is newSizedHandler at a price of 100, with these books.
func limitHandler(bybit, okx *fakeBook) (*Handler, *mockPositionStore) {
	h, ps := newSizedHandler("100", bybitLimits, okxLimits)
	readers := map[string]base.DepthReader{}
	if bybit != nil {
		readers["bybit"] = bybit
	}
	if okx != nil {
		readers["okx"] = okx
	}
	WithDepthReaders(readers)(h)
	return h, ps
}

// createWith asks for a position of qty BTC with these extra fields.
func createWith(t *testing.T, h *Handler, qty string, fields string) *httptest.ResponseRecorder {
	t.Helper()
	if fields != "" {
		fields = "," + fields
	}
	return post(t, h, "/v1/positions", `{"symbol":"`+sizedBTC+`","long_exchange_id":"bybit","long_credential_id":"cred-long",`+
		`"short_exchange_id":"okx","short_credential_id":"cred-short","size_type":"quantity","requested_size":"`+qty+`"`+fields+`}`)
}

// storedPosition is the one position that was stored.
func storedPosition(t *testing.T, ps *mockPositionStore) domain.Position {
	t.Helper()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.positions) != 1 {
		t.Fatalf("%d positions stored, want 1", len(ps.positions))
	}
	for _, p := range ps.positions {
		return *p
	}
	return domain.Position{}
}

func created(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
}

// refusedFor checks that a create was refused with this code, saying all of
// these, and that nothing was stored or asked of position-manager.
func refusedFor(t *testing.T, h *Handler, ps *mockPositionStore, rec *httptest.ResponseRecorder, code string, says ...string) {
	t.Helper()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
	}
	resp := decodeResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != code {
		t.Fatalf("error %+v, want code %s", resp.Error, code)
	}
	for _, want := range append([]string{"no position was created"}, says...) {
		if !strings.Contains(resp.Error.Message, want) {
			t.Errorf("message %q does not mention %q", resp.Error.Message, want)
		}
	}
	if n := storedPositions(ps); n != 0 {
		t.Errorf("%d positions stored, want none", n)
	}
	if sent := h.signals.(*fakeSignaler).published; len(sent) != 0 {
		t.Errorf("position-manager was asked: %v", sent)
	}
}

// Two BTC walk to an impact of 0.15 % on bybit and 0.3 % on okx.
func TestCreatePositionWithinItsMaxImpact(t *testing.T) {
	for _, field := range []string{"max_impact_pct", "slippage_pct"} {
		t.Run(field, func(t *testing.T) {
			bybit, okx := walkedBooks()
			h, ps := limitHandler(bybit, okx)

			created(t, createWith(t, h, "2", `"`+field+`":"0.3"`))

			if got := storedPosition(t, ps).MaxImpactPct; !got.Equal(dec("0.3")) {
				t.Errorf("max impact stored %s, want 0.3", got)
			}
			if len(bybit.reads()) != 1 || len(okx.reads()) != 1 {
				t.Errorf("reads %v and %v, want one each", bybit.reads(), okx.reads())
			}
		})
	}
}

func TestCreatePositionOverItsMaxImpact(t *testing.T) {
	bybit, okx := walkedBooks()
	h, ps := limitHandler(bybit, okx)

	rec := createWith(t, h, "2", `"max_impact_pct":"0.25"`)

	refusedFor(t, h, ps, rec, codeDepthLimit, "okx short leg", "the impact going in is 0.3%", "over the limit of 0.25%", "old")
	if strings.Contains(rec.Body.String(), "bybit long leg") {
		t.Errorf("bybit is within the limit: %s", rec.Body.String())
	}
}

func TestCreatePositionThatABookCannotFill(t *testing.T) {
	bybit, okx := walkedBooks()
	okx.bids = okx.bids[:1] // 1 BTC of the 2 to sell going in
	h, ps := limitHandler(bybit, okx)

	refusedFor(t, h, ps, createWith(t, h, "2", `"max_impact_pct":"50"`), codeDepthLimit,
		"okx short leg", "hold less than 2", "over 0.2%")
}

// Coming out is not looked at: a close is never held back for depth.
func TestCreatePositionIgnoresTheExit(t *testing.T) {
	bybit, okx := walkedBooks()
	bybit.bids = [][2]string{{"99.9", "0.001"}} // cannot take 2 BTC back
	h, _ := limitHandler(bybit, okx)

	created(t, createWith(t, h, "2", `"max_impact_pct":"0.3"`))
}

// The check is of the size of each order: a stepped open is judged by its
// portion, which position-manager checks again before each one.
func TestCreatePositionChecksThePortionOfASteppedOpen(t *testing.T) {
	bybit, okx := walkedBooks()
	h, ps := limitHandler(bybit, okx)

	// 1 BTC is all at the best prices: 0.1 % on bybit and 0.2 % on okx.
	created(t, createWith(t, h, "2", `"portion_size":"1","max_impact_pct":"0.25"`))
	if got := storedPosition(t, ps); got.StepsTotal != 2 {
		t.Errorf("steps %d, want 2", got.StepsTotal)
	}
}

func TestCreatePositionThatCannotBeChecked(t *testing.T) {
	stale, _ := walkedBooks()
	stale.age = 2 * time.Minute
	broken, _ := walkedBooks()
	broken.err = errors.New("the venue is down")
	good, okx := walkedBooks()
	for name, tc := range map[string]struct {
		bybit, okx *fakeBook
		says       []string
	}{
		"stale":      {stale, okx, []string{"bybit long leg", "the book cannot be used"}},
		"unreadable": {broken, okx, []string{"bybit long leg", "the venue is down"}},
		"no reader":  {good, nil, []string{"okx short leg", "no order book is read"}},
	} {
		t.Run(name, func(t *testing.T) {
			h, ps := limitHandler(tc.bybit, tc.okx)
			refusedFor(t, h, ps, createWith(t, h, "2", `"max_impact_pct":"50"`), codeDepthUnavailable, tc.says...)
		})
	}
}

func TestCreatePositionWithoutAMaxImpactReadsNoBook(t *testing.T) {
	bybit, okx := walkedBooks()
	h, ps := limitHandler(bybit, okx)

	created(t, createWith(t, h, "2", ""))

	if got := storedPosition(t, ps).MaxImpactPct; !got.IsZero() {
		t.Errorf("max impact %s, want none", got)
	}
	if len(bybit.reads())+len(okx.reads()) != 0 {
		t.Errorf("reads %v and %v, want none", bybit.reads(), okx.reads())
	}
}

// A limit that is given is a positive number: zero is not "no limit".
func TestCreatePositionRefusesAMaxImpactThatIsNotOne(t *testing.T) {
	for fields, says := range map[string]string{
		`"max_impact_pct":"0"`:                       "max_impact_pct must be a positive number",
		`"max_impact_pct":"-1"`:                      "max_impact_pct must be a positive number",
		`"max_impact_pct":"tight"`:                   "max_impact_pct must be a positive number",
		`"slippage_pct":"0"`:                         "slippage_pct must be a positive number",
		`"max_impact_pct":"1","slippage_pct":"1"`:    "not both",
		`"max_impact_pct":"0.1","slippage_pct":"10"`: "not both",
	} {
		t.Run(fields, func(t *testing.T) {
			bybit, okx := walkedBooks()
			h, ps := limitHandler(bybit, okx)

			rec := createWith(t, h, "2", fields)

			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_max_impact") ||
				!strings.Contains(rec.Body.String(), says) {
				t.Errorf("status %d: %s", rec.Code, rec.Body.String())
			}
			if storedPositions(ps) != 0 || len(bybit.reads()) != 0 {
				t.Errorf("%d stored, %v read", storedPositions(ps), bybit.reads())
			}
		})
	}
}

// The preflight and position creation answer the same: with a limit, a leg over
// it is an error and can_open is false.
func TestPreflightWithAMaxImpact(t *testing.T) {
	preflight := func(t *testing.T, h *Handler, qty, portion, field, limit string) openPreflightResponse {
		body := strings.TrimSuffix(preflightRequestOf(qty, portion), "}") + `,"` + field + `":"` + limit + `"}`
		return reply[openPreflightResponse](t, post(t, h, preflightPath, body))
	}
	errorsOf := func(res openPreflightResponse) []string {
		var out []string
		for _, e := range res.Errors {
			out = append(out, e.Exchange+":"+e.Code)
		}
		return out
	}

	for _, field := range []string{"max_impact_pct", "slippage_pct"} {
		bybit, okx := walkedBooks()
		h, _ := limitHandler(bybit, okx)
		if res := preflight(t, h, "2", "", field, "0.3"); !res.CanOpen || len(res.Errors) != 0 {
			t.Errorf("%s within: %+v", field, res.Errors)
		}
		res := preflight(t, h, "2", "", field, "0.25")
		if res.CanOpen || !slices.Equal(errorsOf(res), []string{"okx:" + codeDepthLimit}) {
			t.Errorf("%s over: can open %v, errors %v", field, res.CanOpen, errorsOf(res))
		}
		if res := preflight(t, h, "2", "1", field, "0.25"); !res.CanOpen {
			t.Errorf("%s stepped: errors %v", field, errorsOf(res))
		}
	}

	bybit, okx := walkedBooks()
	bybit.err = errors.New("the venue is down")
	h, _ := limitHandler(bybit, okx)
	res := preflight(t, h, "2", "", "max_impact_pct", "50")
	if res.CanOpen || !slices.Equal(errorsOf(res), []string{"bybit:" + codeDepthUnavailable}) {
		t.Errorf("unreadable: can open %v, errors %v", res.CanOpen, errorsOf(res))
	}
}

func TestCreatePositionWithAMaxImpactOverTheReadBudget(t *testing.T) {
	bybit, okx := walkedBooks()
	h, ps := limitHandler(bybit, okx)
	for range books.Burst("okx") {
		h.bookLimit.Take("okx")
	}

	rec := createWith(t, h, "2", `"max_impact_pct":"1"`)

	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "depth_rate_limited") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if storedPositions(ps) != 0 || len(okx.reads()) != 0 {
		t.Errorf("%d stored, %v read", storedPositions(ps), okx.reads())
	}
}
