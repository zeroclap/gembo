package e2ebrowser

import (
	"context"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestUsersCreateAndFind(t *testing.T) {
	ctx := context.Background()
	users := NewUsers()
	if got, err := users.GetUserByEmail(ctx, "a@gembo.invalid"); err != nil || got != nil {
		t.Fatalf("an unknown email = %v, %v; want nil, nil as the database gives", got, err)
	}

	u := &domain.User{Email: "a@gembo.invalid", PasswordHash: "hash"}
	if err := users.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if u.ID == "" || u.CreatedAt.IsZero() {
		t.Fatalf("the user was not given an id and a time: %+v", u)
	}
	byEmail, _ := users.GetUserByEmail(ctx, "a@gembo.invalid")
	byID, _ := users.GetUserByID(ctx, u.ID)
	if byEmail == nil || byID == nil || byEmail.ID != u.ID || byID.Email != u.Email {
		t.Fatalf("found by email %+v and by id %+v, want the user", byEmail, byID)
	}

	// What is returned is a copy: a handler that changes it changes nothing stored.
	byEmail.CanResume = true
	if again, _ := users.GetUserByID(ctx, u.ID); again.CanResume {
		t.Error("a change to a returned user reached the store")
	}
	if err := users.CreateUser(ctx, &domain.User{Email: "a@gembo.invalid"}); err == nil {
		t.Error("a second user with the same email was created")
	}
}

func TestUsersCredentialsKeepOneDefaultPerExchange(t *testing.T) {
	ctx := context.Background()
	users := NewUsers()
	add := func(user, exchange, title string, def bool) domain.ExchangeCredential {
		c := &domain.ExchangeCredential{UserID: user, ExchangeID: exchange, Title: title, IsDefault: def}
		if err := users.CreateExchangeCredential(ctx, c); err != nil {
			t.Fatal(err)
		}
		return *c
	}
	first := add("u1", "bybit", "first", true)
	second := add("u1", "bybit", "second", true)
	other := add("u1", "okx", "other", true)
	add("u2", "bybit", "not u1's", true)

	list, _ := users.ListExchangeCredentialsByUserID(ctx, "u1")
	defaults := map[string]string{}
	for _, c := range list {
		if c.IsDefault {
			defaults[c.ExchangeID] = c.Title
		}
	}
	if len(list) != 3 || defaults["bybit"] != "second" || defaults["okx"] != "other" {
		t.Fatalf("u1's credentials and their defaults = %d, %v; want 3, second and other", len(list), defaults)
	}
	if got, _ := users.GetExchangeCredentialByID(ctx, "u2", first.ID); got != nil {
		t.Error("a user read the credential of another")
	}

	// Taking the default back, and changing the title, keeps when it was made.
	first.IsDefault, first.Title = true, "first again"
	if ok, err := users.UpdateExchangeCredential(ctx, &first); err != nil || !ok {
		t.Fatalf("update = %v, %v", ok, err)
	}
	got, _ := users.GetExchangeCredentialByID(ctx, "u1", first.ID)
	prev, _ := users.GetExchangeCredentialByID(ctx, "u1", second.ID)
	if got.Title != "first again" || !got.IsDefault || prev.IsDefault || !got.CreatedAt.Equal(first.CreatedAt) {
		t.Errorf("after the update: %+v and %+v", got, prev)
	}
	if ok, _ := users.UpdateExchangeCredential(ctx, &domain.ExchangeCredential{ID: "none", UserID: "u1"}); ok {
		t.Error("an unknown credential was updated")
	}

	if ok, _ := users.DeleteExchangeCredential(ctx, "u1", other.ID); !ok {
		t.Error("the credential was not deleted")
	}
	if ok, _ := users.DeleteExchangeCredential(ctx, "u1", other.ID); ok {
		t.Error("a credential was deleted twice")
	}
	if all, _ := users.ListExchangeCredentials(ctx); len(all) != 3 {
		t.Errorf("every credential = %d, want 3 (two of u1's, one of u2's)", len(all))
	}
}

func TestUsersWorkspacesAreKeptPerUser(t *testing.T) {
	ctx := context.Background()
	users := NewUsers()
	if got, err := users.GetWorkspaces(ctx, "u1"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no workspaces = %v, %v; want an empty list, which is what the API encodes as []", got, err)
	}
	saved := []domain.ArbitrageWorkspace{{ID: "w1", Symbol: "BTC/USDT:USDT", LongExchange: "bybit", ShortExchange: "okx"}}
	if err := users.SaveWorkspaces(ctx, "u1", saved); err != nil {
		t.Fatal(err)
	}
	saved[0].Symbol = "changed after the save"
	got, _ := users.GetWorkspaces(ctx, "u1")
	if len(got) != 1 || got[0].Symbol != "BTC/USDT:USDT" {
		t.Errorf("u1's workspaces = %+v, want what was saved", got)
	}
	if other, _ := users.GetWorkspaces(ctx, "u2"); len(other) != 0 {
		t.Errorf("u2 has u1's workspaces: %+v", other)
	}
	if err := users.SaveWorkspaces(ctx, "u1", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := users.GetWorkspaces(ctx, "u1"); len(got) != 0 {
		t.Errorf("a save of none left %+v", got)
	}
}
