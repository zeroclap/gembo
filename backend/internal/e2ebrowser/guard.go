package e2ebrowser

// The order guard of the harness (issue #396): the private API's routes for the
// platform's halt and the user's pause over the fake world's records, the real
// admin API that halts and resumes it, and the switches only a test has.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/pkg/guardusage"
	"github.com/zeroclap/gembo/internal/service/adminapi"
	serviceapi "github.com/zeroclap/gembo/internal/service/api"
	"github.com/zeroclap/gembo/internal/store"
)

// StaffEmail is the member of staff who halts the platform through the admin
// API.
const StaffEmail = "staff@gembo.invalid"

// guardRoutes are the routes of the private API that read the halt and the
// pause, and the session, which says what it may do.
var guardRoutes = []string{
	"GET /v1/order-guard",
	"GET /v1/trading/pause",
	"POST /v1/trading/pause",
	"DELETE /v1/trading/pause",
	"GET /v1/auth/session",
	"POST /v1/auth/session",
}

// switchable serves one of two handlers, the one with the browser order switch
// on or the one with it off, as the run's control says.
type switchable struct {
	on      atomic.Bool
	off     http.Handler
	onTrade http.Handler
}

func (s *switchable) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.on.Load() {
		s.onTrade.ServeHTTP(w, r)
		return
	}
	s.off.ServeHTTP(w, r)
}

func newSwitchable(build func(...serviceapi.HandlerOption) http.Handler, guard *e2eprivate.GuardRecords) *switchable {
	opts := []serviceapi.HandlerOption{
		serviceapi.WithOrderGuardStore(guard),
		serviceapi.WithPositionStore(guard),
	}
	return &switchable{off: build(opts...), onTrade: build(append(opts, serviceapi.WithBrowserTrading(true))...)}
}

// control serves the admin API, as staff use it, and what only a test switches.
type control struct {
	srv *http.Server
	url string
}

func startControl(listen string, users *Users, guard *e2eprivate.GuardRecords, prices guardusage.Prices,
	market adminapi.MarketData, denylist store.TokenDenylist, secret string, trading *switchable,
	served chan<- error) (*control, error) {
	totals := adminapi.Totals{Records: guard, Positions: guard, Prices: prices}
	admin, err := adminapi.New(users, guard, totals, denylist, market,
		adminapi.WithJWTSecret(secret), adminapi.WithEnvironment(Environment))
	if err != nil {
		return nil, fmt.Errorf("e2e browser admin api: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", admin)
	mux.HandleFunc("PUT /harness/browser-trading", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			On bool `json:"on"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		trading.on.Store(body.On)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /harness/reset", func(w http.ResponseWriter, r *http.Request) {
		trading.on.Store(false)
		if err := guard.Reset(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	if listen == "" {
		listen = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("e2e browser listen for control: %w", err)
	}
	c := &control{
		srv: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second},
		url: "http://" + ln.Addr().String(),
	}
	go func() {
		if err := c.srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			served <- err
		}
	}()
	return c, nil
}

func (c *control) stop(ctx context.Context) {
	_ = c.srv.Shutdown(ctx)
}
