package postgres_test

// The halt of the whole platform and the record of each (issue #398). Needs
// PostgreSQL (GEMBO_TEST_DATABASE_URL).

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

func TestHaltsAreKept(t *testing.T) {
	ps, _ := ordersFixture(t)
	ctx := context.Background()
	staff := &domain.User{Email: "staff@example.test", PasswordHash: "unused", IsStaff: true}
	if err := ps.CreateUser(ctx, staff); err != nil {
		t.Fatal(err)
	}
	holds := func() (domain.KillSwitch, *domain.PlatformHalt) {
		t.Helper()
		ks, err := ps.KillSwitch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		h, err := ps.CurrentHalt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return ks, h
	}

	back := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	first, started, err := ps.StartHalt(ctx, domain.NewHalt{
		Kind: domain.HaltMaintenance, Source: domain.HaltByStaff, Message: "Back by noon.", Note: "the database moves", ExpectedBack: &back,
	}, staff.ID)
	if err != nil || !started {
		t.Fatalf("halt: %v, started %v", err, started)
	}
	ks, h := holds()
	if !ks.Halted || ks.Reason != "Back by noon." || !ks.Since.Equal(first.StartedAt) {
		t.Errorf("kill switch %+v", ks)
	}
	if h == nil || h.ID != first.ID || h.StartedBy != staff.Email || h.Note != "the database moves" ||
		h.ExpectedBack == nil || !h.ExpectedBack.Equal(back) || h.EndedAt != nil {
		t.Fatalf("current %+v", h)
	}

	again, started, err := ps.StartHalt(ctx, domain.NewHalt{Kind: domain.HaltIncident, Source: domain.HaltByStaff, Message: "other"}, staff.ID)
	if err != nil || started || again.ID != first.ID || again.Message != "Back by noon." {
		t.Errorf("halting again: %+v, %v, %v", again, started, err)
	}

	note := "still moving"
	changed, err := ps.ChangeHalt(ctx, domain.HaltChange{Note: &note, ClearExpectedBack: true}, staff.ID)
	if err != nil || changed.Note != note || changed.ExpectedBack != nil || changed.Message != "Back by noon." || changed.UpdatedBy != staff.Email {
		t.Errorf("changed %+v: %v", changed, err)
	}
	empty := ""
	changed, err = ps.ChangeHalt(ctx, domain.HaltChange{Message: &empty}, staff.ID)
	if err != nil || changed.Message != domain.HaltMaintenance.SuggestedMessage() || changed.Note != note {
		t.Errorf("message taken away: %+v: %v", changed, err)
	}
	if ks, _ := holds(); ks.Reason != domain.HaltMaintenance.SuggestedMessage() {
		t.Errorf("the switch says %q", ks.Reason)
	}

	ended, err := ps.EndHalt(ctx, staff.ID)
	if err != nil || ended == nil || ended.ID != first.ID || ended.EndedAt == nil || ended.EndedBy != staff.Email {
		t.Fatalf("resume: %+v, %v", ended, err)
	}
	if ks, h := holds(); ks != (domain.KillSwitch{}) || h != nil {
		t.Errorf("after resume: %+v, %+v", ks, h)
	}
	if ended, err := ps.EndHalt(ctx, staff.ID); err != nil || ended != nil {
		t.Errorf("resume again: %+v, %v", ended, err)
	}
	if _, err := ps.ChangeHalt(ctx, domain.HaltChange{Note: &note}, staff.ID); !errors.Is(err, store.ErrNotHalted) {
		t.Errorf("change while trading: %v", err)
	}

	second, _, err := ps.StartHalt(ctx, domain.NewHalt{Kind: domain.HaltIncident, Source: domain.HaltByStaff}, staff.ID)
	if err != nil || second.Message != domain.HaltIncident.SuggestedMessage() {
		t.Fatalf("a halt with no message: %+v, %v", second, err)
	}
	all, err := ps.Halts(ctx, 10)
	if err != nil || len(all) != 2 || all[0].ID != second.ID || all[1].ID != first.ID {
		t.Fatalf("history %+v: %v", all, err)
	}
	if one, err := ps.Halts(ctx, 1); err != nil || len(one) != 1 || one[0].ID != second.ID {
		t.Errorf("history of one %+v: %v", one, err)
	}
}

// What the guard found is staff's: its note, never what users are told.
func TestTheGuardsHaltKeepsItsFiguresForStaff(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	if err := ps.HaltByGuard(ctx, "realized loss 123.45 USDT is over the cap of 100"); err != nil {
		t.Fatal(err)
	}
	h, err := ps.CurrentHalt(ctx)
	if err != nil || h == nil || h.Source != domain.HaltByGuard || h.Kind != domain.HaltIncident ||
		h.Message != domain.GuardHaltMessage || !strings.Contains(h.Note, "123.45") || h.StartedBy != "" {
		t.Fatalf("halt %+v: %v", h, err)
	}
	if ks, err := ps.KillSwitch(ctx); err != nil || ks.Reason != domain.GuardHaltMessage {
		t.Errorf("kill switch %+v: %v", ks, err)
	}
	inboxPass(t, ps)
	got := inbox(t, ps, p.UserID)
	if len(got) != 1 {
		t.Fatalf("told %+v", got)
	}
	if strings.Contains(got[0].Title+got[0].Body+got[0].Detail+string(got[0].Data), "123.45") {
		t.Errorf("the figure is told: %+v", got[0])
	}
}

// A halt the release before this one set has no record. It is listed, and
// recorded by whatever changes or ends it.
func TestAHaltWithNoRecordIsRecordedWhenItChanges(t *testing.T) {
	ps, _, url := ordersFixtureAt(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	if _, err := conn.Exec(ctx, `UPDATE order_guard SET halted = TRUE, halted_at = now(), halt_reason = 'set by hand' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}

	h, err := ps.CurrentHalt(ctx)
	if err != nil || h == nil || h.ID != "" || h.Source != domain.HaltByUnknown || h.Message != "set by hand" {
		t.Fatalf("halt %+v: %v", h, err)
	}
	if all, err := ps.Halts(ctx, 10); err != nil || len(all) != 1 || all[0].Source != domain.HaltByUnknown {
		t.Errorf("history %+v: %v", all, err)
	}
	note := "found it"
	changed, err := ps.ChangeHalt(ctx, domain.HaltChange{Note: &note}, "")
	if err != nil || changed.ID == "" || changed.Source != domain.HaltByUnknown || changed.Note != note || !changed.StartedAt.Equal(h.StartedAt) {
		t.Fatalf("changed %+v: %v", changed, err)
	}
	ended, err := ps.EndHalt(ctx, "")
	if err != nil || ended == nil || ended.ID != changed.ID || ended.EndedAt == nil {
		t.Errorf("ended %+v: %v", ended, err)
	}
	if all, err := ps.Halts(ctx, 10); err != nil || len(all) != 1 {
		t.Errorf("history %+v: %v", all, err)
	}
}

// What a halt keeps waiting: a user is told their own, and staff everyone's.
func TestWaitingOpensCountsArmedDealsAndEntries(t *testing.T) {
	ps, p, db := ordersFixtureAt(t)
	ctx := context.Background()
	want := func(userID string, trades, entries int) {
		t.Helper()
		got, err := ps.WaitingOpens(ctx, userID)
		if err != nil {
			t.Fatal(err)
		}
		if got != (domain.WaitingOpens{Trades: trades, Entries: entries}) {
			t.Errorf("waiting %+v, want %d trades and %d entries", got, trades, entries)
		}
	}
	all := func(trades, entries int) {
		t.Helper()
		got, err := ps.AllWaitingOpens(ctx)
		if err != nil || got != (domain.WaitingOpens{Trades: trades, Entries: entries}) {
			t.Errorf("all waiting %+v (%v), want %d trades and %d entries", got, err, trades, entries)
		}
	}
	want(p.UserID, 0, 0)
	all(0, 0)

	arm := func(symbol string, in time.Duration) {
		t.Helper()
		expires := time.Now().UTC().Add(in)
		actor := domain.Actor{Kind: domain.ActorOperator, UserID: p.UserID}
		key := domain.OpportunityKey(p.ArbitrageType, symbol, p.LongExchangeID, p.ShortExchangeID)
		d := &domain.Deal{
			UserID: p.UserID, OpportunityKey: key, Strategy: p.ArbitrageType, Origin: domain.DealOriginOperator,
			CreatedBy: actor, OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1, Key: key, Absent: domain.OfferGone},
			Request: json.RawMessage(`{"symbol":"` + symbol + `"}`), ExpiresAt: &expires,
		}
		stored, err := ps.CreateArmedDeal(ctx, d, domain.DealEvent{
			Kind: domain.EventArmed, At: time.Now().UTC(), Actor: actor, V: domain.DealEventVersion,
			Payload: json.RawMessage(`{}`),
		}, 10)
		if err != nil || !stored {
			t.Fatalf("stored %v, %v", stored, err)
		}
	}
	arm("ETH/USDT:USDT", time.Hour)
	arm("SOL/USDT:USDT", -time.Minute) // its time ran out
	want(p.UserID, 1, 0)

	// A rules deal is an entry, not a trade, before and after its first chunk.
	d, w := armedWithRules(t, ps, p, true)
	want(p.UserID, 1, 1)
	if _, claimed := enterWith(t, ps, p, d, w); !claimed {
		t.Fatal("not entered")
	}
	want(p.UserID, 1, 1)
	all(1, 1)

	other := &domain.User{Email: "other@example.test", PasswordHash: "unused"}
	if err := ps.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	want(other.ID, 0, 0)

	// An earlier release let a user pause their own trading, and its table is
	// still there (issue #406). Nothing reads it: what waits of a user with a row
	// in it can open, so it is counted.
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	if _, err := conn.Exec(ctx, `INSERT INTO trading_pauses (user_id) VALUES ($1::uuid)`, p.UserID); err != nil {
		t.Fatal(err)
	}
	want(p.UserID, 1, 1)
	all(1, 1)
}
