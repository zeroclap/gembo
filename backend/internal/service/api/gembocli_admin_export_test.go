package api

// The admin API beside this one (issue #398), for the tests that run the built
// CLI: halting and resuming are its, and what it does holds here, since the two
// read one database.

import (
	"encoding/json"
	"os"
	"path/filepath"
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

// serveAdmin serves the real admin API over the users of h, and returns its
// address and its halts, whose kill switch is the guard store's.
func serveAdmin(t *testing.T, h *Handler, gs *fakeGuardStore) (string, *storetest.PlatformHalts) {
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
	gs.record = halts.CurrentHalt
	totals := adminapi.Totals{Records: gs, Positions: h.positionStore, Prices: h.store}
	admin, err := adminapi.New(us, halts, totals, h.denylist, adminapi.WithJWTSecret(testAdminSecret), adminapi.WithEnvironment("ci"))
	if err != nil {
		t.Fatal(err)
	}
	return gemboServer(t, admin).URL, halts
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

// addAdmin serves the admin API beside the driver's, and signs its CLI in to it
// as staff.
func (d *DriverAPI) addAdmin(t *testing.T, gs *fakeGuardStore) *DriverAPI {
	t.Helper()
	d.AdminURL, _ = serveAdmin(t, d.h, gs)
	raw, err := json.Marshal(map[string]any{"version": 1, "sessions": map[string]any{
		d.URL:      map[string]string{"token": testToken()},
		d.AdminURL: map[string]string{"token": staffToken(t, staffUserID)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.ConfigDir, "sessions.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return d
}
