package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
)

// BenchmarkAuthenticatedRequest is what the two reads that every authenticated
// request makes cost (issue #112, operating constraint 6 in AGENTS.md): the denylist in Redis
// and the user in PostgreSQL. All three variants run the real middleware and a
// handler that does nothing else (GET /v1/exchanges on an empty registry):
//
//	in-memory:      both reads against a map, so every cost of the checks but the
//	                trips, which is about what a request cost before them.
//	redis:          the denylist in Redis, the user in memory.
//	redis+postgres: both for real.
//
// The differences are the added latency of each read. The Redis variants skip
// when none answers on localhost:6379 (database 15), and the last also needs
// GEMBO_TEST_DATABASE_URL. Both servers are on this machine: the network between
// the api and each of them in production is not in the numbers, so add a round
// trip to each.
func BenchmarkAuthenticatedRequest(b *testing.B) {
	run := func(b *testing.B, token string, opts ...HandlerOption) {
		opts = append(opts, WithJWTSecret(testJWTSecret), WithTokenTTL(time.Hour))
		h := NewHandler(base.NewRegistry(), &mockStore{}, opts...)
		b.ReportAllocs()
		for b.Loop() {
			req := httptest.NewRequest(http.MethodGet, "/v1/exchanges", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
		}
	}
	memoryUsers := func() HandlerOption {
		us := newMockUserStore()
		us.usersByID["test-user-id"] = &domain.User{ID: "test-user-id", Email: "test@example.com"}
		return WithUserStore(us)
	}

	b.Run("in-memory", func(b *testing.B) {
		run(b, testToken(), memoryUsers(), WithTokenDenylist(newFakeDenylist()))
	})
	b.Run("redis", func(b *testing.B) {
		rc := skipWithoutRedis(b)
		b.Cleanup(func() { _ = rc.Close() })
		run(b, testToken(), memoryUsers(), WithTokenDenylist(redistore.New(rc)))
	})
	b.Run("redis+postgres", func(b *testing.B) {
		rc := skipWithoutRedis(b)
		b.Cleanup(func() { _ = rc.Close() })
		ctx := context.Background()
		ps, err := pgstore.New(ctx, startuptest.Database(b))
		if err != nil {
			b.Fatalf("connect: %v", err)
		}
		b.Cleanup(ps.Close)
		if err := ps.RunMigrations(); err != nil {
			b.Fatalf("migrate: %v", err)
		}
		user := &domain.User{Email: "bench@example.test", PasswordHash: "unused"}
		if err := ps.CreateUser(ctx, user); err != nil {
			b.Fatalf("create user: %v", err)
		}
		token := tokenWithClaims(testJWTSecret, jwt.MapClaims{"sub": user.ID})
		run(b, token, WithUserStore(ps), WithTokenDenylist(redistore.New(rc)))
	})
}
