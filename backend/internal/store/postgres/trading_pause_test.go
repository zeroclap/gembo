package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #398.

func TestTradingPauseIsOneUsersAndKeepsItsFirstTime(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := &domain.User{Email: "other@example.test", PasswordHash: "unused"}
	if err := ps.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	read := func(userID string) *time.Time {
		t.Helper()
		at, err := ps.TradingPause(ctx, userID)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	if at := read(p.UserID); at != nil {
		t.Fatalf("a new user is paused since %v", at)
	}
	must(ps.PauseTrading(ctx, p.UserID))
	first := read(p.UserID)
	if first == nil || first.IsZero() {
		t.Fatalf("paused at %v", first)
	}
	must(ps.PauseTrading(ctx, p.UserID))
	if again := read(p.UserID); again == nil || !again.Equal(*first) {
		t.Errorf("paused again at %v, want %v", again, first)
	}
	if at := read(other.ID); at != nil {
		t.Errorf("another user is paused since %v", at)
	}
	must(ps.ResumeTrading(ctx, other.ID))
	if read(p.UserID) == nil {
		t.Error("another user's resume ended the pause")
	}
	must(ps.ResumeTrading(ctx, p.UserID))
	must(ps.ResumeTrading(ctx, p.UserID))
	if at := read(p.UserID); at != nil {
		t.Errorf("resumed, and paused since %v", at)
	}
	// A pause that cannot be read is an error, never "not paused".
	if _, err := ps.TradingPause(ctx, "not-a-user-id"); err == nil {
		t.Error("no error for an id that is none")
	}
}

func TestWaitingOpensCountsArmedDealsAndEntries(t *testing.T) {
	ps, p := ordersFixture(t)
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
	want(p.UserID, 0, 0)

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

	other := &domain.User{Email: "other@example.test", PasswordHash: "unused"}
	if err := ps.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	want(other.ID, 0, 0)

	// What staff are told before a resume: everyone's, without what a user who
	// has paused their own trading has waiting.
	all := func(trades, entries int) {
		t.Helper()
		got, err := ps.AllWaitingOpens(ctx)
		if err != nil || got != (domain.WaitingOpens{Trades: trades, Entries: entries}) {
			t.Errorf("all waiting %+v (%v), want %d trades and %d entries", got, err, trades, entries)
		}
	}
	all(1, 1)
	if err := ps.PauseTrading(ctx, p.UserID); err != nil {
		t.Fatal(err)
	}
	all(0, 0)
	want(p.UserID, 1, 1)
}
