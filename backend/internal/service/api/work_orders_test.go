package api

// These tests are for issue #362: arming a deal with entry and exit rules, and
// the routes of the work orders.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store"
)

// fakeWorkStore keeps work orders over the position store's deals and
// positions.
type fakeWorkStore struct {
	store.WorkOrderStore
	ps     *mockPositionStore
	orders []*domain.WorkOrder
}

func (f *fakeWorkStore) add(w *domain.WorkOrder) {
	w.ID = fmt.Sprintf("00000000-0000-4000-9000-%012d", len(f.orders)+1)
	w.CreatedAt = time.Now().UTC()
	row := *w
	f.orders = append(f.orders, &row)
}

func (f *fakeWorkStore) CreateArmedWorkDeal(ctx context.Context, d *domain.Deal, w *domain.WorkOrder,
	armed domain.DealEvent, most int) (bool, error) {
	stored, err := f.ps.CreateArmedDeal(ctx, d, armed, most)
	if err != nil || !stored {
		return stored, err
	}
	w.DealID, w.UserID = d.ID, d.UserID
	f.add(w)
	return true, nil
}

func (f *fakeWorkStore) CreateWorkOrder(ctx context.Context, w *domain.WorkOrder, events ...domain.DealEvent) (bool, error) {
	for _, o := range f.orders {
		if o.PositionID == w.PositionID && o.State != domain.WorkEnded {
			return false, store.ErrWorkOrderExists
		}
	}
	f.add(w)
	return true, f.ps.AppendDealEvents(ctx, events...)
}

func (f *fakeWorkStore) find(id string) *domain.WorkOrder {
	for _, o := range f.orders {
		if o.ID == id {
			return o
		}
	}
	return nil
}

func (f *fakeWorkStore) GetWorkOrder(_ context.Context, userID, id string) (*domain.WorkOrder, error) {
	o := f.find(id)
	if o == nil || o.UserID != userID {
		return nil, nil
	}
	row := *o
	// A deal that was cancelled ended its order.
	if d := f.ps.deals[o.DealID]; d != nil && d.State == domain.DealStateCancelled {
		row.State, row.EndReason = domain.WorkEnded, domain.WorkCancelled
	}
	return &row, nil
}

func (f *fakeWorkStore) ListWorkOrders(ctx context.Context, userID string, all bool) ([]domain.WorkOrder, error) {
	var out []domain.WorkOrder
	for _, o := range f.orders {
		row, _ := f.GetWorkOrder(ctx, userID, o.ID)
		if row != nil && (all || row.State != domain.WorkEnded) {
			out = append(out, *row)
		}
	}
	return out, nil
}

func (f *fakeWorkStore) ChangeWorkOrder(ctx context.Context, id string, change store.WorkOrderChange) (*domain.WorkOrder, error) {
	o := f.find(id)
	if o == nil {
		return nil, nil
	}
	row := *o
	events, err := change(&row)
	if err != nil {
		return o, err
	}
	*o = row
	if err := f.ps.AppendDealEvents(ctx, events...); err != nil {
		return nil, err
	}
	return &row, nil
}

type workFixture struct {
	t       *testing.T
	h       *Handler
	ps      *mockPositionStore
	st      *mockStore
	work    *fakeWorkStore
	signals *fakeSignaler
}

// newWorkFixture is armHandler with a work order store and funding rates: the
// long leg pays 0.01 % and the short leg is paid 0.05 % each 8 hours.
func newWorkFixture(t *testing.T) *workFixture {
	t.Helper()
	h, ps, st, signals := armHandler(t)
	f := &workFixture{t: t, h: h, ps: ps, st: st, signals: signals, work: &fakeWorkStore{ps: ps}}
	WithWorkOrderStore(f.work)(h)
	now := time.Now()
	market := h.store.(*offerStore).marketDataStore
	books := map[string]base.DepthReader{}
	for venue, rate := range map[string]string{"bybit": "0.0001", "okx": "0.0005"} {
		market.fundingRates = append(market.fundingRates, domain.FundingRate{
			ExchangeID: venue, Symbol: sizedBTC, Rate: dec(rate), IntervalHours: 8, FetchedAt: now,
		})
		k := st.tickers[marketKey(venue, sizedBTC)]
		k.Bid, k.Ask = dec("59999"), dec("60001")
		k.SourceTime, k.ReceivedAt, k.QuoteReceivedAt = now, now, now
		st.tickers[marketKey(venue, sizedBTC)] = k
		books[venue] = &fakeBook{bids: [][2]string{{"59999", "1000000"}}, asks: [][2]string{{"60001", "1000000"}}}
	}
	WithDepthReaders(books)(h)
	return f
}

func (f *workFixture) do(method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, newAuthRequest(method, path, strings.NewReader(body)))
	return rec
}

type workReply struct {
	ID        string             `json:"id"`
	Phase     domain.WorkPhase   `json:"phase"`
	State     domain.WorkState   `json:"state"`
	Entry     *domain.EntryTerms `json:"entry"`
	Exit      *domain.ExitTerms  `json:"exit"`
	EndReason string             `json:"end_reason"`
	Now       *struct {
		Rules    []workRuleNow     `json:"rules"`
		StopLoss *workConditionNow `json:"stop_loss"`
		Expires  *int64            `json:"entry_expires_in_ms"`
		MaxHold  *int64            `json:"max_hold_in_ms"`
	} `json:"now"`
	Baseline  domain.WorkBaseline `json:"baseline"`
	Warnings  []string            `json:"warnings"`
	WorkOrder *workReply          `json:"work_order"`
}

func (f *workFixture) reply(rec *httptest.ResponseRecorder, status int) workReply {
	f.t.Helper()
	var out struct {
		Data workReply `json:"data"`
	}
	if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		f.t.Fatalf("status %d, want %d: %s", rec.Code, status, rec.Body)
	}
	return out.Data
}

func (f *workFixture) refused(rec *httptest.ResponseRecorder, status int, code string) string {
	f.t.Helper()
	resp := decodeResponse(f.t, rec)
	if rec.Code != status || resp.Error == nil || resp.Error.Code != code {
		f.t.Errorf("status %d, want %d %s: %s", rec.Code, status, code, rec.Body)
		return ""
	}
	return resp.Error.Message
}

func rules(t *testing.T, figure domain.Figure, op domain.RuleOp, limit string) []map[string]any {
	t.Helper()
	return []map[string]any{{"conditions": []map[string]any{{"figure": figure, "op": op, "limit": limit}}}}
}

// rulesBody arms a trade of 0.01 BTC that enters while funding is above 5 % a
// year and exits when the exit spread is below minus 1 %.
func rulesBody(t *testing.T, edit map[string]any) string {
	t.Helper()
	body := map[string]any{
		"min_net_apr": nil,
		"entry":       map[string]any{"rules": rules(t, domain.FigureFundingAPR, domain.OpAbove, "5")},
		"exit": map[string]any{"rules": rules(t, domain.FigureFundingAPR, domain.OpBelow, "0"),
			"stop_loss_spread_pct": "3", "max_hold_duration": 86400, "at_max_hold": "close"},
	}
	for k, v := range edit {
		body[k] = v
	}
	return armBody(t, body)
}

func (f *workFixture) armRules(edit map[string]any) workReply {
	f.t.Helper()
	return f.reply(f.do("POST", "/v1/deals", rulesBody(f.t, edit)), http.StatusCreated)
}

func TestArmingWithRulesStoresTheOrder(t *testing.T) {
	f := newWorkFixture(t)
	got := f.armRules(nil)

	if len(f.work.orders) != 1 || len(f.ps.positions) != 0 || len(f.signals.published) != 0 {
		t.Fatalf("%d orders, %d positions, signals %v", len(f.work.orders), len(f.ps.positions), f.signals.published)
	}
	o := f.work.orders[0]
	if o.Phase != domain.WorkEntry || o.State != domain.WorkWaiting || o.Strategy != domain.ArbitrageTypeFunding ||
		o.Entry.ConfirmForMs != 5000 || !o.Entry.ChunkSize.IsZero() || o.Entry.MaxImpactPct.String() != "0.5" ||
		o.Entry.ExpiresAt.IsZero() || o.Exit == nil || o.Exit.MaxHoldMs != 86_400_000 ||
		o.Exit.StopLossSpreadPct.String() != "3" || o.Exit.SizeType != domain.SizeTypeQuantity {
		t.Errorf("order %+v, entry %+v, exit %+v", o, o.Entry, o.Exit)
	}
	// What the market was is kept, to judge the wait by.
	if !o.Baseline.FundingAPR.Valid || !o.Baseline.FundingAPR.Decimal.Equal(dec("43.8")) ||
		!o.Baseline.EntrySpread.Valid || !o.Baseline.ExitSpread.Valid {
		t.Errorf("baseline %+v", o.Baseline)
	}
	now := got.WorkOrder.Now
	if now == nil || len(now.Rules) != 1 || !now.Rules[0].Met || now.Rules[0].Conditions[0].Value.Decimal.String() != "43.8" ||
		now.Expires == nil || *now.Expires <= 0 || now.StopLoss == nil || now.StopLoss.Met {
		t.Errorf("now %+v", now)
	}
	// An exit that looks at funding alone is taken, with a warning.
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "funding alone") {
		t.Errorf("warnings %v", got.Warnings)
	}
	kinds := []domain.DealEventKind{}
	for _, e := range f.ps.events {
		kinds = append(kinds, e.Kind)
	}
	if !slices.Equal(kinds, []domain.DealEventKind{domain.EventArmed, domain.EventWorkChanged}) {
		t.Errorf("events %v", kinds)
	}

	// An entry on the spread alone is a spread deal.
	f = newWorkFixture(t)
	f.armRules(map[string]any{"entry": map[string]any{"rules": rules(t, domain.FigureSpread, domain.OpAbove, "1")},
		"exit": nil})
	if o := f.work.orders[0]; o.Strategy != domain.ArbitrageTypeSpread || o.Exit != nil {
		t.Errorf("order %+v", o)
	}
}

func TestArmingWithRulesRefusesWhatShouldNotBeActedOn(t *testing.T) {
	exit := func(edit map[string]any) map[string]any {
		out := map[string]any{"rules": rules(t, domain.FigureSpread, domain.OpBelow, "0"),
			"max_hold_duration": 3600, "at_max_hold": "keep"}
		for k, v := range edit {
			out[k] = v
		}
		return out
	}
	entry := func(edit map[string]any) map[string]any {
		out := map[string]any{"rules": rules(t, domain.FigureSpread, domain.OpAbove, "1")}
		for k, v := range edit {
			out[k] = v
		}
		return out
	}
	for name, c := range map[string]struct {
		edit map[string]any
		code string
	}{
		"a net edge bound":        {map[string]any{"min_net_apr": "5"}, codeNotWithRules},
		"a portion size":          {map[string]any{"portion_size": "0.005"}, codeNotWithRules},
		"a target spread":         {map[string]any{"target_spread_pct": "1"}, codeNotWithRules},
		"a max hold of its own":   {map[string]any{"max_hold_duration": 60}, codeNotWithRules},
		"no max impact":           {map[string]any{"max_impact_pct": ""}, codeInvalidMaxImpact},
		"no expiry":               {map[string]any{"expires_at": nil}, codeInvalidExpiresAt},
		"exit without entry":      {map[string]any{"entry": nil}, codeInvalidRules},
		"no rule":                 {map[string]any{"entry": map[string]any{"rules": []any{}}}, codeInvalidRules},
		"a chunk over the size":   {map[string]any{"entry": entry(map[string]any{"chunk_size": "1"})}, codeInvalidChunk},
		"a chunk under minimum":   {map[string]any{"entry": entry(map[string]any{"chunk_size": "0.0001"})}, "order_size_rejected"},
		"an exit chunk too small": {map[string]any{"exit": exit(map[string]any{"chunk_size": "0.0001"})}, "order_size_rejected"},
		"a long confirm":          {map[string]any{"entry": entry(map[string]any{"confirm_for_ms": 3_600_000})}, codeInvalidConfirm},
		"no max hold":             {map[string]any{"exit": exit(map[string]any{"max_hold_duration": 0})}, codeInvalidMaxHold},
		"no max hold action":      {map[string]any{"exit": exit(map[string]any{"at_max_hold": ""})}, codeInvalidMaxHold},
		"a stop-loss of nothing":  {map[string]any{"exit": exit(map[string]any{"stop_loss_spread_pct": "0"})}, codeInvalidStopLoss},
		"rules that overlap": {map[string]any{
			"entry": entry(nil), "exit": exit(map[string]any{"rules": rules(t, domain.FigureSpread, domain.OpBelow, "2")}),
		}, codeInvalidRules},
		"an entry past the stop": {map[string]any{
			"entry": entry(nil), "exit": exit(map[string]any{"stop_loss_spread_pct": "0.5"}),
		}, codeInvalidRules},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkFixture(t)
			f.t = t
			f.refused(f.do("POST", "/v1/deals", rulesBody(t, c.edit)), http.StatusBadRequest, c.code)
			if len(f.work.orders) != 0 || len(f.ps.deals) != 0 {
				t.Errorf("stored %d orders and %d deals", len(f.work.orders), len(f.ps.deals))
			}
		})
	}

	// Entered at once, a deal takes no rules.
	f := newWorkFixture(t)
	f.refused(f.do("POST", "/v1/deals", rulesBody(t, map[string]any{"enter": "now", "expires_at": nil})),
		http.StatusBadRequest, codeInvalidRules)
}

func TestWorkOrderRoutes(t *testing.T) {
	f := newWorkFixture(t)
	id := f.armRules(nil).WorkOrder.ID

	var list struct {
		Data []workReply `json:"data"`
	}
	rec := f.do("GET", "/v1/work-orders", "")
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Data) != 1 || list.Data[0].ID != id {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
	if got := f.reply(f.do("GET", "/v1/work-orders/"+id, ""), http.StatusOK); got.ID != id || got.Now == nil {
		t.Errorf("%+v", got)
	}
	f.refused(f.do("GET", "/v1/work-orders/00000000-0000-4000-9000-000000000099", ""), http.StatusNotFound, "not_found")
	f.refused(f.do("GET", "/v1/work-orders/nonsense", ""), http.StatusNotFound, "not_found")

	// Change the entry rule; the exit stays.
	change := func(v map[string]any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	got := f.reply(f.do("PUT", "/v1/work-orders/"+id, change(map[string]any{
		"entry": map[string]any{"rules": rules(t, domain.FigureFundingAPR, domain.OpAbove, "50"), "confirm_for_ms": 0},
	})), http.StatusOK)
	if got.Entry.Rules[0].String() != "funding_apr > 50" || got.Entry.ConfirmForMs != 0 || got.Entry.ExpiresAt.IsZero() ||
		got.Entry.MaxImpactPct.String() != "0.5" || got.Exit == nil || got.Now.Rules[0].Met {
		t.Errorf("%+v", got)
	}
	f.refused(f.do("PUT", "/v1/work-orders/"+id, "{}"), http.StatusBadRequest, "missing_field")
	f.refused(f.do("PUT", "/v1/work-orders/"+id, change(map[string]any{
		"entry": map[string]any{"rules": rules(t, domain.FigureFundingAPR, domain.OpBelow, "-1")},
	})), http.StatusBadRequest, codeInvalidRules)

	// Cancel the exit rules alone, then all of it: the deal never entered, so
	// it is cancelled with it.
	f.refused(f.do("DELETE", "/v1/work-orders/"+id+"?side=both", ""), http.StatusBadRequest, codeInvalidWorkSide)
	if got := f.reply(f.do("DELETE", "/v1/work-orders/"+id+"?side=exit", ""), http.StatusOK); got.Exit != nil ||
		got.State != domain.WorkWaiting {
		t.Errorf("%+v", got)
	}
	f.refused(f.do("DELETE", "/v1/work-orders/"+id+"?side=exit", ""), http.StatusConflict, codeNoExitRules)
	if got := f.reply(f.do("DELETE", "/v1/work-orders/"+id, ""), http.StatusOK); got.State != domain.WorkEnded || got.Now != nil {
		t.Errorf("%+v", got)
	}
	if d := f.ps.deals[f.work.orders[0].DealID]; d.State != domain.DealStateCancelled {
		t.Errorf("deal %s", d.State)
	}
	f.refused(f.do("DELETE", "/v1/work-orders/"+id, ""), http.StatusConflict, codeWorkOrderEnded)
	f.refused(f.do("PUT", "/v1/work-orders/"+id, "{}"), http.StatusBadRequest, "missing_field")
}

// entered is an armed order as it is after a chunk: it holds a position.
func (f *workFixture) entered(edit map[string]any) (*domain.WorkOrder, *domain.Position) {
	f.t.Helper()
	f.armRules(edit)
	o := f.work.orders[len(f.work.orders)-1]
	p := openPositionFor(f.ps)
	o.PositionID = p.ID
	return o, p
}

func TestCancellingTheEntryOfAHeldPositionLeavesItsExit(t *testing.T) {
	f := newWorkFixture(t)
	o, _ := f.entered(nil)

	o.State = domain.WorkSending
	f.refused(f.do("DELETE", "/v1/work-orders/"+o.ID+"?side=entry", ""), http.StatusConflict, codeChunkInFlight)
	o.State = domain.WorkWaiting

	got := f.reply(f.do("DELETE", "/v1/work-orders/"+o.ID+"?side=entry", ""), http.StatusOK)
	if got.Phase != domain.WorkExit || got.State != domain.WorkWaiting || got.Exit == nil {
		t.Errorf("%+v", got)
	}
	f.refused(f.do("DELETE", "/v1/work-orders/"+o.ID+"?side=entry", ""), http.StatusConflict, codeEntryOver)
	f.refused(f.do("PUT", "/v1/work-orders/"+o.ID, rulesBody(t, nil)), http.StatusConflict, codeEntryOver)
	if got := f.reply(f.do("DELETE", "/v1/work-orders/"+o.ID+"?side=exit", ""), http.StatusOK); got.State != domain.WorkEnded ||
		got.EndReason != domain.WorkCancelled {
		t.Errorf("%+v", got)
	}

	// Without exit rules, cancelling the entry ends the order.
	f = newWorkFixture(t)
	o, p := f.entered(map[string]any{"exit": nil})
	if got := f.reply(f.do("DELETE", "/v1/work-orders/"+o.ID+"?side=entry", ""), http.StatusOK); got.State != domain.WorkEnded {
		t.Errorf("%+v", got)
	}
	if p.Status != domain.PositionStatusOpen {
		t.Errorf("position %s: a cancel sends nothing", p.Status)
	}
}

const workPositionID = "00000000-0000-4000-a000-000000000001"

// openWorkPosition is an open position that exit rules can be put on.
func (f *workFixture) openWorkPosition(edit func(*domain.Position)) *domain.Position {
	p := openPositionFor(f.ps)
	delete(f.ps.positions, p.ID)
	opened := time.Now().Add(-time.Hour)
	p.ID, p.DealID, p.OpenedAt = workPositionID, "00000000-0000-4000-8000-000000000077", &opened
	p.SizeType, p.RequestedSize, p.ArbitrageType = domain.SizeTypeQuantity, dec("0.5"), domain.ArbitrageTypeFunding
	if edit != nil {
		edit(p)
	}
	f.ps.positions[p.ID] = p
	return p
}

func attachBody(t *testing.T, edit map[string]any) string {
	t.Helper()
	exit := map[string]any{"rules": rules(t, domain.FigureFundingAPR, domain.OpBelow, "0"),
		"chunk_size": "0.1", "stop_loss_spread_pct": "3", "max_hold_duration": 86400, "at_max_hold": "close"}
	for k, v := range edit {
		exit[k] = v
	}
	raw, err := json.Marshal(map[string]any{"position_id": workPositionID, "exit": exit})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestExitRulesOnAnOpenPosition(t *testing.T) {
	f := newWorkFixture(t)
	f.openWorkPosition(nil)
	got := f.reply(f.do("POST", "/v1/work-orders", attachBody(t, nil)), http.StatusCreated)
	if got.Phase != domain.WorkExit || got.State != domain.WorkWaiting || got.Entry != nil || got.Exit == nil ||
		got.Exit.ChunkSize.String() != "0.1" || got.Now == nil || got.Now.MaxHold == nil {
		t.Fatalf("%+v", got)
	}
	// The max hold counts from when the position was opened.
	if left := time.Duration(*got.Now.MaxHold) * time.Millisecond; left > 23*time.Hour+time.Minute || left < 22*time.Hour {
		t.Errorf("max hold left %s", left)
	}
	f.refused(f.do("POST", "/v1/work-orders", attachBody(t, nil)), http.StatusConflict, codeWorkOrderExists)

	// The size of a position with a running order is not changed.
	f.refused(f.do("POST", "/v1/positions/"+workPositionID+"/size", `{"action":"reduce","size_type":"quantity","size":"0.1"}`),
		http.StatusConflict, codeWorkOrderActive)

	// Exit rules change while they wait, and can be cancelled.
	id := got.ID
	changed := f.reply(f.do("PUT", "/v1/work-orders/"+id, strings.Replace(attachBody(t, map[string]any{
		"rules": rules(t, domain.FigureSpread, domain.OpBelow, "5")}), `"position_id":"`+workPositionID+`",`, "", 1)), http.StatusOK)
	if changed.Exit.Rules[0].String() != "spread < 5" || len(changed.Warnings) != 1 ||
		!strings.Contains(changed.Warnings[0], "holds now") {
		t.Errorf("%+v", changed)
	}
}

func TestExitRulesThatWouldCloseAtOnceAreRefused(t *testing.T) {
	for name, c := range map[string]struct {
		position func(*domain.Position)
		exit     map[string]any
		status   int
		code     string
	}{
		"max hold passed": {nil, map[string]any{"max_hold_duration": 60}, http.StatusConflict, codeMaxHoldPassed},
		// The books are 2 USD wide on 60000: closing costs about 0.003 %.
		"stop-loss reached": {nil, map[string]any{"stop_loss_spread_pct": "0.001"}, http.StatusConflict, codeStopLossReached},
		"thresholds of its own": {func(p *domain.Position) { p.TargetSpreadPct = dec("0.1") }, nil,
			http.StatusConflict, codeHasThresholds},
		"not open":  {func(p *domain.Position) { p.Status = domain.PositionStatusClosing }, nil, http.StatusConflict, "invalid_status"},
		"net_apr":   {nil, map[string]any{"rules": rules(t, domain.FigureNetAPR, domain.OpBelow, "0")}, http.StatusBadRequest, codeInvalidRules},
		"tiny":      {nil, map[string]any{"chunk_size": "0.0001"}, http.StatusBadRequest, "order_size_rejected"},
		"not yours": {func(p *domain.Position) { p.UserID = "somebody-else" }, nil, http.StatusNotFound, "not_found"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkFixture(t)
			f.t = t
			f.openWorkPosition(c.position)
			f.refused(f.do("POST", "/v1/work-orders", attachBody(t, c.exit)), c.status, c.code)
			if len(f.work.orders) != 0 {
				t.Errorf("stored %d orders", len(f.work.orders))
			}
		})
	}
	f := newWorkFixture(t)
	f.refused(f.do("POST", "/v1/work-orders", `{"position_id":"x"}`), http.StatusBadRequest, "missing_field")
	f.h.workStore = nil
	f.refused(f.do("GET", "/v1/work-orders", ""), http.StatusServiceUnavailable, codeWorkNotAvailable)
}

func TestHeldBaseQty(t *testing.T) {
	if got := heldBaseQty(decimal.Zero, dec("50"), dec("0.01")); !got.Equal(dec("0.5")) {
		t.Errorf("%s", got)
	}
}
