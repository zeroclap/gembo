package api

// The gembo commands that change a stored key or a position, and health and
// flush (issues #142 to #146), run as the built CLI against the real handlers.
// See gembocli_contract_test.go for why.

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// gemboWithInput is gembo for commands that are answered on stdin.
func gemboWithInput(t *testing.T, h http.Handler) func(stdin string, args ...string) cliRun {
	t.Helper()
	srv := gemboServer(t, h)
	return func(stdin string, args ...string) cliRun { return runGembo(t, srv.URL, stdin, args...) }
}

// undeletableUserStore refuses a delete the way the store does for an account
// that a position refers to.
type undeletableUserStore struct{ *mockUserStore }

func (undeletableUserStore) DeleteExchangeCredential(context.Context, string, string) (bool, error) {
	return false, fmt.Errorf("delete exchange credential: %w", store.ErrCredentialInUse)
}

func TestGemboCLIUpdatesAndRemovesACredential(t *testing.T) {
	h := newTestHandler(newMockPositionStore(), &mockStore{})
	us := h.userStore.(*mockUserStore)
	srv := gemboServer(t, h)
	cli := func(stdin string, args ...string) cliRun { return runGembo(t, srv.URL, stdin, args...) }
	stored := func(id string) *domain.ExchangeCredential {
		t.Helper()
		c, err := us.GetExchangeCredentialByID(context.Background(), "test-user-id", id)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	t.Run("a new title leaves the key and the default as they were", func(t *testing.T) {
		cli("", "credentials", "update", "-title", "renamed", "cred-short").want(t, 0, "Updated credential cred-short", "renamed")
		c := stored("cred-short")
		if c.Title != "renamed" || c.APIKey != "k" || c.APISecret != "s" || c.Passphrase != "p" || !c.IsDefault {
			t.Errorf("stored = %+v", *c)
		}
	})

	t.Run("the default flag can be taken away alone", func(t *testing.T) {
		cli("", "credentials", "update", "-default=false", "cred-long").want(t, 0)
		c := stored("cred-long")
		if c.IsDefault || c.Title != "Bybit" || c.APIKey != "k" || c.APISecret != "s" {
			t.Errorf("stored = %+v", *c)
		}
	})

	t.Run("a new key replaces key, secret and passphrase", func(t *testing.T) {
		const key, secret, passphrase = "contract-new-key-0123456789", "contract-secret-DO-NOT-PRINT", "contract-pass-DO-NOT-PRINT"
		r := cli(key+"\n"+secret+"\n"+passphrase+"\n", "credentials", "update", "-new-key", "-secrets-stdin", "cred-short")
		r.want(t, 0, "6789")
		for _, s := range []string{key, secret, passphrase} {
			if strings.Contains(r.stdout+r.stderr, s) {
				t.Errorf("%q is in the output:\n%s%s", s, r.stdout, r.stderr)
			}
		}
		c := stored("cred-short")
		if c.APIKey != key || c.APISecret != secret || c.Passphrase != passphrase || c.Title != "renamed" || !c.IsDefault {
			t.Errorf("stored = %+v", *c)
		}
	})

	t.Run("a removal asks, then removes", func(t *testing.T) {
		cli("n\n", "credentials", "remove", "cred-long").want(t, 1, "ledger rows and equity snapshots", "not confirmed")
		if stored("cred-long") == nil {
			t.Fatal("removed without a yes")
		}
		cli("y\n", "credentials", "remove", "cred-long").want(t, 0, "Removed credential")
		if stored("cred-long") != nil {
			t.Error("still stored")
		}
	})

	t.Run("the API's refusal to remove is printed", func(t *testing.T) {
		h.userStore = undeletableUserStore{us}
		cli("", "credentials", "remove", "-yes", "cred-short").want(t, 1, "credential_in_use", "positions refer to this credential")
		if stored("cred-short") == nil {
			t.Error("removed")
		}
	})
}

// managerThat is a position-manager that listens and, as it takes a request, does
// act to a copy of the position. The copy is what the store then holds, so that
// the position in the API's reply stays as it was.
func managerThat(ps *mockPositionStore, act func(p *domain.Position)) *fakeSignaler {
	return &fakeSignaler{listeners: 1, during: func(context.Context) {
		ps.mu.Lock()
		defer ps.mu.Unlock()
		p := *ps.positions["p1"]
		act(&p)
		ps.positions["p1"] = &p
	}}
}

func TestGemboCLIChangesTheSizeOfAPosition(t *testing.T) {
	// ready is a handler with an open position of 0.5 on each leg, and a
	// position-manager that does nothing with what it is asked.
	ready := func(t *testing.T) (*Handler, *mockPositionStore, *fakeSignaler, func(stdin string, args ...string) cliRun) {
		t.Helper()
		h, ps := newGuardHandler(&fakeGuardStore{})
		openPositionFor(ps)
		signals := &fakeSignaler{listeners: 1}
		h.signals = signals
		srv := gemboServer(t, h)
		return h, ps, signals, func(stdin string, args ...string) cliRun { return runGembo(t, srv.URL, stdin, args...) }
	}
	channel := rediskey.UserPositionResize("test-user-id")

	t.Run("nothing is asked without a yes", func(t *testing.T) {
		_, _, signals, cli := ready(t)
		cli("n\n", "positions", "increase", "p1", "0.011").want(t, 1, "not confirmed")
		if len(signals.published) != 0 {
			t.Errorf("published %v", signals.published)
		}
	})

	for _, action := range []string{"increase", "reduce"} {
		t.Run(action+" reaches position-manager", func(t *testing.T) {
			_, _, signals, cli := ready(t)
			cli("", "positions", action, "-yes", "p1", "0.011").want(t, 0, "Asked position-manager to "+action)
			want := fmt.Sprintf(`{"position_id":"p1","action":%q,"delta_base_qty":"0.011"}`, action)
			if got := signals.published[channel]; got != want {
				t.Errorf("published %q, want %q", got, want)
			}
		})
	}

	t.Run("the API's refusals are printed", func(t *testing.T) {
		h, ps, _, cli := ready(t)
		cli("", "positions", "increase", "-yes", "p1", "0.0105").want(t, 1, "order_size_rejected", "[amount_step] bybit")
		cli("", "positions", "reduce", "-yes", "p1", "0.6").want(t, 1, "reduce_exceeds_position")
		h.signals = &fakeSignaler{}
		cli("", "positions", "reduce", "-yes", "p1", "0.011").want(t, 1, "position_manager_unavailable")
		ps.mu.Lock()
		ps.positions["p1"].Status = domain.PositionStatusClosing
		ps.mu.Unlock()
		cli("", "positions", "reduce", "-yes", "p1", "0.011").want(t, 1, "invalid_status", "current: closing")
	})

	t.Run("-wait sees both legs move", func(t *testing.T) {
		h, ps, _, cli := ready(t)
		h.signals = managerThat(ps, func(p *domain.Position) {
			p.LongFilledBaseQty, p.ShortFilledBaseQty = dec("0.511"), dec("0.511")
		})
		cli("", "positions", "increase", "-yes", "-wait", "1m", "p1", "0.011").want(t, 0, "increased by 0.011", "long 0.5 -> 0.511", "short 0.5 -> 0.511")
	})

	// The message is the one position-manager writes, from the constants both
	// sides read.
	for name, note := range map[string]string{"a failure": domain.ChangeFailedNote, "a refusal": domain.ChangeNotSentNote} {
		t.Run("-wait exits 1 on "+name+" recorded after the 202", func(t *testing.T) {
			h, ps, _, cli := ready(t)
			message := fmt.Sprintf(domain.SizeChangeNote, domain.SizeActionReduce, dec("0.011")) + note + "short leg: rejected"
			h.signals = managerThat(ps, func(p *domain.Position) { p.ErrorMessage = message })
			cli("", "positions", "reduce", "-yes", "-wait", "1m", "p1", "0.011").want(t, 1, "the change failed", message)
		})
	}
}

func TestGemboCLIAddsMargin(t *testing.T) {
	ready := func(t *testing.T) (*Handler, *mockPositionStore, *fakeSignaler, func(stdin string, args ...string) cliRun) {
		t.Helper()
		h, ps := newGuardHandler(&fakeGuardStore{})
		p := openPositionFor(ps)
		p.ShortCollateral, p.ShortMarginRatio, p.ShortLiquidationPrice = dec("40"), dec("0.09"), dec("71000")
		signals := &fakeSignaler{listeners: 1}
		h.signals = signals
		srv := gemboServer(t, h)
		return h, ps, signals, func(stdin string, args ...string) cliRun { return runGembo(t, srv.URL, stdin, args...) }
	}
	add := []string{"positions", "add-margin", "-leg", "short"}

	t.Run("nothing is asked without a yes, or for nothing or less", func(t *testing.T) {
		_, _, signals, cli := ready(t)
		cli("n\n", append(add, "p1", "12.5")...).want(t, 1, "collateral 40", "margin ratio 0.09", "liquidation price 71000", "not confirmed")
		cli("", append(add, "-yes", "p1", "0")...).want(t, 2)
		cli("", append(add, "-yes", "p1", "-12.5")...).want(t, 2)
		if len(signals.published) != 0 {
			t.Errorf("published %v", signals.published)
		}
	})

	t.Run("the transfer reaches position-manager", func(t *testing.T) {
		_, _, signals, cli := ready(t)
		cli("", append(add, "-yes", "p1", "12.5")...).want(t, 0, "Asked position-manager", "transfer transfer-1")
		want := `{"position_id":"p1","transfer_id":"transfer-1"}`
		if got := signals.published[rediskey.UserPositionMargin("test-user-id")]; got != want {
			t.Errorf("published %q, want %q", got, want)
		}
		cli("", "positions", "show", "p1").want(t, 0, "Margin transfers:", "short 12.5 USDT  requested")
		cli("", append(add, "-yes", "p1", "1")...).want(t, 1, "margin_transfer_in_flight")
	})

	t.Run("-wait exits 1 on a failed transfer", func(t *testing.T) {
		h, _, _, cli := ready(t)
		h.signals = managerThatEnds(h, domain.MarginTransferFailed, "insufficient balance")
		cli("", append(add, "-yes", "-wait", "1m", "p1", "12.5")...).want(t, 1, "the transfer failed", "insufficient balance")
	})

	t.Run("after an unknown transfer it has to be named", func(t *testing.T) {
		h, _, _, cli := ready(t)
		h.signals = managerThatEnds(h, domain.MarginTransferUnknown, "no reply")
		cli("", append(add, "-yes", "-wait", "1m", "p1", "12.5")...).want(t, 1,
			"it is not known whether the margin was added", "-after-unknown transfer-1")
		cli("", append(add, "-yes", "p1", "12.5")...).want(t, 1, "margin_transfer_unknown", "-after-unknown")
		cli("", append(add, "-yes", "-after-unknown", "transfer-1", "p1", "12.5")...).want(t, 0, "Asked position-manager")
	})

	t.Run("to a distance, with the amount the API works out", func(t *testing.T) {
		h, ps, _, cli := ready(t)
		// Half a base unit at a maintenance rate of 1%, liquidated 10% above the mark.
		now := time.Now().UTC()
		p := ps.positions["p1"]
		p.ShortMarkPrice, p.ShortLiquidationPrice, p.ShortMarginReadAt = dec("61000"), dec("67100"), &now
		p.ShortMaintenanceMargin, p.ShortNotional = dec("305"), dec("30500")
		cli("y\n", "positions", "add-margin", "-leg", "short", "-to-distance", "30", "p1").want(t, 0,
			"from 10.0% away to 30.0%", "about 79300", "Add 6161 USDT", "Asked position-manager to add 6161 USDT")
		got := h.marginStore.(*storetest.MarginTransfers).All()
		if len(got) != 1 || !got[0].Amount.Equal(dec("6161")) {
			t.Errorf("stored %+v", got)
		}
		cli("", "positions", "list").want(t, 0, "TO LIQUIDATION", "10.0%")
	})

	t.Run("-wait sees the transfer done", func(t *testing.T) {
		h, _, _, cli := ready(t)
		h.signals = managerThatEnds(h, domain.MarginTransferDone, "")
		cli("", append(add, "-yes", "-wait", "1m", "p1", "12.5")...).want(t, 0, "Margin added", "12.5 USDT")
	})
}

func TestGemboCLIAutoMargin(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	p := openPositionFor(ps)
	now := time.Now().UTC()
	p.LongMarkPrice, p.LongLiquidationPrice, p.LongMarginReadAt = dec("61000"), dec("55000"), &now
	p.LongCollateral, p.LongMaintenanceMargin, p.LongNotional = dec("3000"), dec("150"), dec("30500")
	p.ShortMarginMode = "cross"
	transfers := &storetest.MarginTransfers{}
	h.marginStore = transfers
	h.marginTopUps = &storetest.MarginTopUps{Transfers: transfers}
	srv := gemboServer(t, h)
	cli := func(stdin string, args ...string) cliRun {
		return runGembo(t, srv.URL, stdin, append([]string{"positions", "auto-margin", "p1"}, args...)...)
	}

	cli("").want(t, 0, "not added by itself", "not covered: the leg is on cross margin")
	cli("n\n", "on").want(t, 1, "by itself", "not confirmed")
	cli("", "on", "-yes").want(t, 1, "under the trigger", "-now")
	cli("", "on", "-yes", "-now", "-trigger", "25", "-target", "40").want(t, 0,
		"under 25% from liquidation, to put it back to 40%", "long  bybit")
	cli("", "on", "-yes", "-now", "-trigger", "50").want(t, 1, "invalid_levels")
	cli("", "-h").want(t, 0, "-after-unknown")
	cli("", "off").want(t, 0, "not added by itself")
}

func TestGemboCLIMarginClose(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	p := openPositionFor(ps)
	now := time.Now().UTC()
	p.LongMarkPrice, p.LongLiquidationPrice, p.LongMarginReadAt = dec("61000"), dec("57000"), &now
	p.LongCollateral, p.LongMaintenanceMargin, p.LongNotional = dec("3000"), dec("150"), dec("30500")
	h.marginCloses = &storetest.MarginCloses{}
	srv := gemboServer(t, h)
	cli := func(stdin string, args ...string) cliRun {
		return runGembo(t, srv.URL, stdin, append([]string{"positions", "margin-close", "p1"}, args...)...)
	}

	cli("").want(t, 0, "not closed by itself")
	cli("n\n", "on").want(t, 1, "Close both legs", "not confirmed")
	cli("", "on", "-yes").want(t, 1, "at or under 8%", "-now")
	cli("", "on", "-yes", "-now").want(t, 0, "8% from liquidation or nearer")
	cli("", "on", "-yes", "-now", "-trigger", "95").want(t, 1, "invalid_levels")
	cli("", "-h").want(t, 0, "never closes one leg")
	cli("", "off").want(t, 0, "not closed by itself")
}

// managerThatEnds is a position-manager that ends the transfer it is asked for.
func managerThatEnds(h *Handler, state domain.MarginTransferState, why string) *fakeSignaler {
	return &fakeSignaler{listeners: 1, during: func(ctx context.Context) {
		transfers := h.marginStore.(*storetest.MarginTransfers)
		for _, m := range transfers.All() {
			if m.State.InFlight() {
				m.State, m.Error = state, why
				_, _ = transfers.FinishMarginTransfer(ctx, &m)
			}
		}
	}}
}

func TestGemboCLIDeletesAPendingPosition(t *testing.T) {
	ps := newMockPositionStore()
	p := openPositionFor(ps)
	cli := gemboWithInput(t, newTestHandler(ps, &mockStore{}))

	for _, status := range []domain.PositionStatus{domain.PositionStatusOpen, domain.PositionStatusClosed, domain.PositionStatusFailed} {
		p.Status = status
		cli("", "positions", "delete", "-yes", "p1").want(t, 1, "invalid_status", "only pending positions can be deleted")
	}
	p.Status = domain.PositionStatusPending
	cli("n\n", "positions", "delete", "p1").want(t, 1, "sends no order", "not confirmed")
	if n := storedPositions(ps); n != 1 {
		t.Fatalf("stored positions = %d before a yes, want 1", n)
	}
	cli("y\n", "positions", "delete", "p1").want(t, 0, "Deleted position p1")
	if n := storedPositions(ps); n != 0 {
		t.Errorf("stored positions = %d, want 0", n)
	}
	cli("", "positions", "delete", "-yes", "p1").want(t, 1, "not_found")
}

// flushCounter is a store that says how often it was flushed.
type flushCounter struct {
	*mockStore
	flushes *int
}

func (s flushCounter) FlushAll(context.Context) (int64, error) {
	*s.flushes++
	return 17, nil
}

func TestGemboCLIHealthAndFlush(t *testing.T) {
	flushes := 0
	h := newTestHandler(newMockPositionStore(), &mockStore{})
	h.store = flushCounter{&mockStore{}, &flushes}
	cli := gemboWithInput(t, h)

	t.Run("flush asks, then says how many keys went", func(t *testing.T) {
		cli("n\n", "flush").want(t, 1, "not confirmed")
		if flushes != 0 {
			t.Fatalf("flushed %d times without a yes", flushes)
		}
		cli("y\n", "flush").want(t, 0, "Deleted 17 key(s)")
		got := oneJSON[map[string]int](t, cli("", "-json", "flush", "-yes"))
		if want := map[string]int{"deleted_keys": 17}; !maps.Equal(got, want) {
			t.Errorf("flush -json = %v, want %v", got, want)
		}
	})

	t.Run("health needs no sign-in", func(t *testing.T) {
		srv := gemboServer(t, h)
		env := map[string]string{"GEMBO_CONFIG_DIR": t.TempDir()}
		runGemboWithEnv(t, env, "", "-api", srv.URL, "health").want(t, 0, "answers")
	})

	t.Run("health shows the funding history the collector reports", func(t *testing.T) {
		settled := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
		with := NewHandler(historyRegistry(), &mockStore{}, WithFundingHistoryStatus(historyStatuses{
			byVenue: map[string]domain.FundingHistoryStatus{"bybit": {
				ExchangeID: "bybit", Tracked: 842, Complete: 800, Pending: 40, Errors: 2,
				NewestSettlementAt: settled, UpdatedAt: settled,
			}},
		}))
		srv := gemboServer(t, with)
		env := map[string]string{"GEMBO_CONFIG_DIR": t.TempDir()}
		run := runGemboWithEnv(t, env, "", "-api", srv.URL, "health")
		run.want(t, 0, "answers")
		for _, want := range []string{"bybit  842        800       40       2       2h 0m ago", "okx    not reported"} {
			run.want(t, 0, want)
		}
	})

	t.Run("health of an API that is down", func(t *testing.T) {
		down := httptest.NewServer(h)
		down.Close()
		env := map[string]string{"GEMBO_CONFIG_DIR": t.TempDir()}
		runGemboWithEnv(t, env, "", "-api", down.URL, "health").want(t, 1, "does not answer")
	})
}
