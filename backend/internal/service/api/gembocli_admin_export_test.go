package api

// The admin API beside this one (issue #398), for the tests that run the built
// CLI: halting and resuming are its, and what it does holds here, since the two
// read one database.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/apitoken"
	"github.com/zeroclap/gembo/internal/service/adminapi"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

const (
	testAdminSecret = "test-admin-signing-key-0123456789abcdef"
	staffUserID     = "staff-1"
	staffEmail      = "staff@example.test"
)

// flushCounter is market data that says how often it was deleted.
type flushCounter struct{ flushes atomic.Int64 }

func (c *flushCounter) FlushAll(context.Context) (int64, error) {
	c.flushes.Add(1)
	return 17, nil
}

// serveAdmin serves the real admin API over the users of h, and returns its
// address, its halts, whose kill switch is the guard store's, and its market
// data.
func serveAdmin(t *testing.T, h *Handler, gs *fakeGuardStore) (string, *storetest.PlatformHalts, *flushCounter) {
	t.Helper()
	us := h.userStore.(*mockUserStore)
	us.mu.Lock()
	if us.usersByID[staffUserID] == nil {
		u := &domain.User{ID: staffUserID, Email: staffEmail, IsStaff: true}
		us.usersByID[u.ID], us.usersByEmail[u.Email] = u, u
	}
	us.mu.Unlock()
	halts := &storetest.PlatformHalts{
		Emails:   map[string]string{staffUserID: staffEmail},
		OnSwitch: func(ks domain.KillSwitch) { gs.kill = ks },
	}
	market := &flushCounter{}
	gs.record = halts.CurrentHalt
	totals := adminapi.Totals{Records: gs, Positions: h.positionStore, Prices: h.store}
	admin, err := adminapi.New(us, halts, totals, h.denylist, market, adminapi.WithJWTSecret(testAdminSecret), adminapi.WithEnvironment("ci"))
	if err != nil {
		t.Fatal(err)
	}
	return gemboServer(t, admin).URL, halts, market
}

// staffToken is a token of the admin API for the user.
func staffToken(t *testing.T, userID string) string {
	t.Helper()
	tok, err := apitoken.Issue(testAdminSecret, apitoken.AdminAudience, userID, staffEmail, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok.Signed
}

// addAdmin serves the admin API beside the driver's, and signs gembo-admin in
// to it as staff.
func (d *DriverAPI) addAdmin(t *testing.T, gs *fakeGuardStore) *DriverAPI {
	t.Helper()
	d.AdminURL, _, _ = serveAdmin(t, d.h, gs)
	writeSessions(t, d.ConfigDir, "admin-sessions.json", d.AdminURL, staffToken(t, staffUserID))
	return d
}
