package api

// The browser order switch (issue #396, browser_switch.go): with it off, a
// browser session is refused whatever sends or arms an order, switches a
// protection on or resumes the order guard; gembo's token and halting are not.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// behindTheSwitch is the list of issue #396: what a browser session may not ask
// while the switch is off. Rules are created by POST /v1/work-orders and by
// POST /v1/deals, which is also how a deal is armed.
var behindTheSwitch = []string{
	"POST /v1/positions",
	"POST /v1/deals",
	"POST /v1/positions/{id}/close",
	"POST /v1/positions/{id}/size",
	"POST /v1/positions/{id}/margin",
	"POST /v1/work-orders",
	"PUT /v1/work-orders/{id}",
	"PUT /v1/positions/{id}/margin/auto",
	"PUT /v1/positions/{id}/margin/close",
	"POST /v1/order-guard/resume",
	// Resuming one's own pause can let what waits open (issue #398).
	"DELETE /v1/trading/pause",
}

// writesOutsideTheSwitch are the other routes that are not plain reads, which a
// browser session keeps while the switch is off, each with why. A route that
// sends or arms an order, lets one be sent later or takes the halt off does not
// belong here.
var writesOutsideTheSwitch = func() map[string]string {
	out := map[string]string{}
	add := func(why string, patterns ...string) {
		for _, p := range patterns {
			out[p] = why
		}
	}
	add("signs in or out", "POST /v1/auth/login", "POST /v1/auth/session", "POST /v1/auth/logout",
		"POST /v1/auth/logout-all")
	add("halting always works", "POST /v1/order-guard/halt")
	add("pausing your own trading always works", "POST /v1/trading/pause")
	add("a preview or a simulation", "POST /v1/positions/preflight-open",
		"POST /v1/arbitrage/funding/simulate", "POST /v1/arbitrage/spread/simulate")
	add("cancels a deal or rules", "POST /v1/deals/{id}/cancel", "DELETE /v1/work-orders/{id}")
	add("deletes a pending position", "DELETE /v1/positions/{id}")
	add("switches a protection off", "DELETE /v1/positions/{id}/margin/auto",
		"DELETE /v1/positions/{id}/margin/close")
	add("moving money has a switch of its own, which issue #396 leaves out",
		"POST /v1/moves", "POST /v1/moves/{id}/continue", "POST /v1/moves/{id}/stop",
		"POST /v1/moves/{id}/resolve", "POST /v1/moves/pause", "DELETE /v1/moves/pause",
		"PUT /v1/move-limits/{coin}", "DELETE /v1/move-limits/{coin}",
		"POST /v1/account/transfer-keys", "DELETE /v1/account/transfer-keys/{id}")
	add("keeps, checks or removes a key or an account's name; sends nothing",
		"POST /v1/account/credentials", "PUT /v1/account/credentials/{id}",
		"DELETE /v1/account/credentials/{id}", "POST /v1/account/credentials/{id}/check",
		"PUT /v1/account/venue-accounts/{id}", "POST /v1/account/venue-keys",
		"DELETE /v1/account/venue-keys/{id}")
	add("records or follows what was moved by hand; sends nothing",
		"PUT /v1/wallets/activity/{id}/purpose", "POST /v1/transfers", "POST /v1/transfers/{id}/match",
		"POST /v1/transfers/{id}/confirm", "POST /v1/transfers/{id}/cancel",
		"PUT /v1/rebalance/settings/{coin}", "DELETE /v1/rebalance/settings/{coin}")
	add("a setting of what a user is shown or told", "PUT /v1/account/workspaces",
		"PUT /v1/liquidation-warnings", "PUT /v1/rule-warnings", "POST /v1/notifications/read",
		"POST /v1/notification-destinations", "PUT /v1/notification-destinations/{id}",
		"DELETE /v1/notification-destinations/{id}", "POST /v1/notification-destinations/{id}/test")
	add("works figures out again from stored fills", "POST /v1/pnl/recompute")
	add("clears cached market data", "DELETE /v1/flush")
	add("a feed that only reads", "/v1/arbitrage/ws")
	return out
}()

// A new route that changes something is put on one side of the switch by
// whoever adds it: it cannot be left out without this failing.
func TestEveryWriteIsBehindTheBrowserSwitchOrSaysWhyNot(t *testing.T) {
	h := newTestHandler(newMockPositionStore(), &mockStore{})
	registered := map[string]bool{}
	var held []string
	for _, r := range h.routes() {
		registered[r.pattern] = true
		_, outside := writesOutsideTheSwitch[r.pattern]
		if r.trading {
			held = append(held, r.pattern)
		}
		switch read := strings.HasPrefix(r.pattern, "GET "); {
		case read && (r.trading || outside):
			t.Errorf("%s is a read: it belongs on neither side", r.pattern)
		case !read && r.trading && outside:
			t.Errorf("%s is behind the switch and in writesOutsideTheSwitch", r.pattern)
		case !read && !r.trading && !outside:
			t.Errorf("%s changes something and is on neither side of the browser order switch: register it "+
				"with trading (routes.go), or name it in writesOutsideTheSwitch with why a browser session "+
				"keeps it while the switch is off", r.pattern)
		}
	}
	for pattern := range writesOutsideTheSwitch {
		if !registered[pattern] {
			t.Errorf("writesOutsideTheSwitch names %s, which is no route", pattern)
		}
	}
	want := slices.Clone(behindTheSwitch)
	slices.Sort(want)
	slices.Sort(held)
	if !slices.Equal(held, want) {
		t.Errorf("routes behind the switch:\n%q\nwant the list of issue #396:\n%q", held, want)
	}
}

// send asks h as the browser app does, with the session cookie and the app's
// origin, or as gembo does, with a bearer token.
func send(h *Handler, browser bool, method, path, body string) *httptest.ResponseRecorder {
	WithWebOrigins(appOrigin)(h)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if browser {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: testToken()})
		req.Header.Set("Origin", appOrigin)
	} else {
		req.Header.Set("Authorization", "Bearer "+testToken())
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// switchCase is one request on a handler on which it succeeds.
type switchCase struct {
	h                  *Handler
	method, path, body string
	status             int         // what it answers when it is not refused
	done               func() bool // whether it was carried out, or anything of it stored or asked
}

// pendingWith adds to the handler's setting up what a case needs, as gembo
// would, which the switch does not hold.
func pendingWith(t *testing.T, h *Handler, method, path, body string, status int) {
	t.Helper()
	if rec := send(h, false, method, path, body); rec.Code != status {
		t.Fatalf("set up %s %s: status %d: %s", method, path, rec.Code, rec.Body)
	}
}

// tradingCases is a request for each route behind the switch.
var tradingCases = map[string]func(t *testing.T) switchCase{
	"POST /v1/positions": func(t *testing.T) switchCase {
		h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
		signals := &fakeSignaler{listeners: 1}
		h.signals = signals
		return switchCase{h: h, method: "POST", path: "/v1/positions",
			body: `{"symbol":"` + sizedBTC + `","long_exchange_id":"bybit","long_credential_id":"cred-long",
				"short_exchange_id":"okx","short_credential_id":"cred-short","size_type":"price","requested_size":"1000"}`,
			status: http.StatusCreated,
			done:   func() bool { return len(ps.positions) > 0 || len(ps.deals) > 0 || len(signals.published) > 0 }}
	},
	"POST /v1/deals": func(t *testing.T) switchCase {
		h, ps, _, signals := armHandler(t)
		return switchCase{h: h, method: "POST", path: "/v1/deals", body: armBody(t, nil), status: http.StatusCreated,
			done: func() bool { return len(ps.positions) > 0 || len(ps.deals) > 0 || len(signals.published) > 0 }}
	},
	"POST /v1/positions/{id}/close": func(t *testing.T) switchCase {
		h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
		signals := &fakeSignaler{listeners: 1}
		h.signals = signals
		p := openPositionFor(ps)
		return switchCase{h: h, method: "POST", path: "/v1/positions/p1/close", status: http.StatusOK,
			done: func() bool { return p.Status != domain.PositionStatusOpen || len(signals.published) > 0 }}
	},
	"POST /v1/positions/{id}/size": func(t *testing.T) switchCase {
		h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
		signals := &fakeSignaler{listeners: 1}
		h.signals = signals
		openPositionFor(ps)
		return switchCase{h: h, method: "POST", path: "/v1/positions/p1/size",
			body: `{"action":"increase","delta_base_qty":"0.011"}`, status: http.StatusAccepted,
			done: func() bool { return len(signals.published) > 0 }}
	},
	"POST /v1/positions/{id}/margin": func(t *testing.T) switchCase {
		h, _, transfers, _ := marginHandler(t)
		signals := &fakeSignaler{listeners: 1}
		h.signals = signals
		return switchCase{h: h, method: "POST", path: "/v1/positions/p1/margin",
			body: `{"leg":"short","amount":"12.5"}`, status: http.StatusAccepted,
			done: func() bool { return len(transfers.All()) > 0 || len(signals.published) > 0 }}
	},
	"POST /v1/work-orders": func(t *testing.T) switchCase {
		f := newWorkFixture(t)
		f.openWorkPosition(nil)
		return switchCase{h: f.h, method: "POST", path: "/v1/work-orders", body: attachBody(t, nil),
			status: http.StatusCreated, done: func() bool { return len(f.work.orders) > 0 }}
	},
	"PUT /v1/work-orders/{id}": func(t *testing.T) switchCase {
		f := newWorkFixture(t)
		f.openWorkPosition(nil)
		pendingWith(t, f.h, "POST", "/v1/work-orders", attachBody(t, nil), http.StatusCreated)
		o := f.work.orders[0]
		return switchCase{h: f.h, method: "PUT", path: "/v1/work-orders/" + o.ID,
			body:   `{"exit":` + exitOf(t, attachBody(t, map[string]any{"chunk_size": "0.2"})) + `}`,
			status: http.StatusOK,
			done:   func() bool { return !f.work.orders[0].Exit.ChunkSize.Equal(dec("0.1")) }}
	},
	"PUT /v1/positions/{id}/margin/auto": func(t *testing.T) switchCase {
		h, _, tops, _, _ := topUpHandler(t)
		return switchCase{h: h, method: "PUT", path: "/v1/positions/p1/margin/auto", status: http.StatusOK,
			done: func() bool {
				m, err := tops.GetMarginTopUp(context.Background(), "test-user-id", "p1")
				return err != nil || m != nil
			}}
	},
	"PUT /v1/positions/{id}/margin/close": func(t *testing.T) switchCase {
		h, _, closes, _ := marginCloseHandler(t)
		return switchCase{h: h, method: "PUT", path: "/v1/positions/p1/margin/close", status: http.StatusOK,
			done: func() bool {
				m, err := closes.GetMarginClose(context.Background(), "test-user-id", "p1")
				return err != nil || m != nil
			}}
	},
	"POST /v1/order-guard/resume": func(t *testing.T) switchCase {
		gs := &fakeGuardStore{kill: domain.KillSwitch{Halted: true}}
		h, _ := newGuardHandler(gs)
		return switchCase{h: h, method: "POST", path: "/v1/order-guard/resume", status: http.StatusOK,
			done: func() bool { return !gs.kill.Halted }}
	},
	"DELETE /v1/trading/pause": func(t *testing.T) switchCase {
		gs := &fakeGuardStore{paused: map[string]time.Time{"test-user-id": time.Now()}}
		h, _ := newGuardHandler(gs)
		return switchCase{h: h, method: "DELETE", path: "/v1/trading/pause", status: http.StatusOK,
			done: func() bool { return len(gs.paused) == 0 }}
	},
}

// Issue #396, "Done when": with the switch off, each route listed is refused for
// a browser session, and gembo still works.
func TestTheSwitchRefusesABrowserSessionEveryTradingRoute(t *testing.T) {
	for _, pattern := range behindTheSwitch {
		setUp, ok := tradingCases[pattern]
		if !ok {
			t.Errorf("no case for %s", pattern)
			continue
		}
		for _, who := range []struct {
			name                 string
			browser, on, refused bool
		}{
			{"browser, switch off", true, false, true},
			{"gembo, switch off", false, false, false},
			{"browser, switch on", true, true, false},
		} {
			t.Run(pattern+"/"+who.name, func(t *testing.T) {
				c := setUp(t)
				if who.on {
					WithBrowserTrading(true)(c.h)
				}
				rec := send(c.h, who.browser, c.method, c.path, c.body)

				if !who.refused {
					if rec.Code != c.status || !c.done() {
						t.Fatalf("status %d, want %d and it carried out: %s", rec.Code, c.status, rec.Body)
					}
					return
				}
				want := msgBrowserTradingOff
				if pattern == "DELETE /v1/trading/pause" {
					want = msgBrowserResumeTradingOff // it names the command
				}
				resp := decodeResponse(t, rec)
				if rec.Code != http.StatusForbidden || resp.Error == nil ||
					resp.Error.Code != codeBrowserTradingOff || resp.Error.Message != want {
					t.Errorf("status %d, error %+v: want 403 %s with the reason", rec.Code, resp.Error,
						codeBrowserTradingOff)
				}
				if c.done() {
					t.Error("refused, and something was done all the same")
				}
			})
		}
	}
}

// What only stops or lowers something stays with the switch off.
func TestABrowserSessionKeepsHaltingAndCancellingWithTheSwitchOff(t *testing.T) {
	kept := map[string]func(t *testing.T) switchCase{
		"halt": func(t *testing.T) switchCase {
			gs := &fakeGuardStore{}
			h, _ := newGuardHandler(gs)
			return switchCase{h: h, method: "POST", path: "/v1/order-guard/halt", status: http.StatusOK,
				done: func() bool { return gs.kill.Halted }}
		},
		"preflight": func(t *testing.T) switchCase {
			h, _, _, _ := armHandler(t)
			return switchCase{h: h, method: "POST", path: "/v1/positions/preflight-open",
				body: `{"symbol":"` + sizedBTC + `","long_exchange_id":"bybit","short_exchange_id":"okx",
					"size_type":"quantity","requested_size":"0.01"}`,
				status: http.StatusOK}
		},
		"funding simulation": func(t *testing.T) switchCase {
			return simulationCase("funding", `"long_exchange_id":"bybit","short_exchange_id":"okx",
				"size_type":"quantity","quantity":"0.5","slippage_pct":"0"`)
		},
		"spread simulation": func(t *testing.T) switchCase {
			return simulationCase("spread", `"buy_exchange_id":"bybit","sell_exchange_id":"okx",
				"position_size":"1000","target_spread_pct":"0.05","slippage_pct":"0"`)
		},
		"pause your own trading": func(t *testing.T) switchCase {
			gs := &fakeGuardStore{}
			h, _ := newGuardHandler(gs)
			return switchCase{h: h, method: "POST", path: "/v1/trading/pause", status: http.StatusOK,
				done: func() bool { return len(gs.paused) == 1 }}
		},
		"cancel a deal": func(t *testing.T) switchCase {
			ps := newMockPositionStore()
			h := newTestHandler(ps, &mockStore{})
			waitingDeal(ps, domain.DealStateArmed)
			return switchCase{h: h, method: "POST", path: "/v1/deals/" + waitingID + "/cancel", status: http.StatusOK,
				done: func() bool { return ps.deals[waitingID].State == domain.DealStateCancelled }}
		},
		"cancel rules": func(t *testing.T) switchCase {
			f := newWorkFixture(t)
			f.openWorkPosition(nil)
			pendingWith(t, f.h, "POST", "/v1/work-orders", attachBody(t, nil), http.StatusCreated)
			return switchCase{h: f.h, method: "DELETE", path: "/v1/work-orders/" + f.work.orders[0].ID,
				status: http.StatusOK, done: func() bool { return f.work.orders[0].State == domain.WorkEnded }}
		},
		"delete a pending position": func(t *testing.T) switchCase {
			ps := newMockPositionStore()
			h := newTestHandler(ps, &mockStore{})
			openPositionFor(ps).Status = domain.PositionStatusPending
			return switchCase{h: h, method: "DELETE", path: "/v1/positions/p1", status: http.StatusNoContent,
				done: func() bool { return ps.positions["p1"] == nil }}
		},
		"switch automatic top-up off": func(t *testing.T) switchCase {
			h, _, tops, _, _ := topUpHandler(t)
			pendingWith(t, h, "PUT", "/v1/positions/p1/margin/auto", "", http.StatusOK)
			return switchCase{h: h, method: "DELETE", path: "/v1/positions/p1/margin/auto", status: http.StatusOK,
				done: func() bool {
					m, err := tops.GetMarginTopUp(context.Background(), "test-user-id", "p1")
					return err == nil && m == nil
				}}
		},
		"switch closing before a liquidation off": func(t *testing.T) switchCase {
			h, _, closes, _ := marginCloseHandler(t)
			pendingWith(t, h, "PUT", "/v1/positions/p1/margin/close", "", http.StatusOK)
			return switchCase{h: h, method: "DELETE", path: "/v1/positions/p1/margin/close", status: http.StatusOK,
				done: func() bool {
					m, err := closes.GetMarginClose(context.Background(), "test-user-id", "p1")
					return err == nil && m == nil
				}}
		},
	}
	for name, setUp := range kept {
		t.Run(name, func(t *testing.T) {
			c := setUp(t)
			rec := send(c.h, true, c.method, c.path, c.body)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, c.status, rec.Body)
			}
			if c.done != nil && !c.done() {
				t.Errorf("not carried out: %s", rec.Body)
			}
		})
	}
}

// A client is told what the session may do, and the reason the API would give
// for a refusal, both when it signs in and when it asks again.
func TestTheSessionSaysWhatItMayDoAndWhyNot(t *testing.T) {
	off := refused(codeBrowserTradingOff, msgBrowserTradingOff)
	noRight := refused(codeResumeNotAllowed, msgResumeNotAllowed)
	for name, c := range map[string]struct {
		on, canResume bool
		trade, resume permission
	}{
		"switch off":                     {false, true, off, off},
		"switch off, no right to resume": {false, false, off, off},
		"switch on":                      {true, true, allowed(), allowed()},
		"switch on, no right to resume":  {true, false, allowed(), noRight},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSessionFixture(t)
			WithBrowserTrading(c.on)(f.h)
			f.users.usersByID["operator-1"].CanResume = c.canResume
			want := sessionPermissions{Trade: c.trade, Resume: c.resume}

			signedIn := f.signInRequest(appOrigin, authTestEmail, authTestPassword)
			if got := readSession(t, signedIn).Permissions; got != want {
				t.Errorf("signing in says %+v, want %+v", got, want)
			}
			asked := f.request(http.MethodGet, "/v1/auth/session", sessionCookie(t, signedIn).Value, appOrigin, "")
			if got := readSession(t, asked).Permissions; got != want {
				t.Errorf("the session says %+v, want %+v", got, want)
			}

			// A token is not held to the switch, whatever it is set to.
			token := sessionPermissions{Trade: allowed(), Resume: allowed()}
			if !c.canResume {
				token.Resume = noRight
			}
			if got := readSession(t, f.do(http.MethodGet, "/v1/auth/session", f.login(t), "")).Permissions; got != token {
				t.Errorf("a token is told %+v, want %+v", got, token)
			}
		})
	}
}

// exitOf is the exit terms of a request that attaches exit rules.
func exitOf(t *testing.T, body string) string {
	t.Helper()
	var attach struct {
		Exit json.RawMessage `json:"exit"`
	}
	if err := json.Unmarshal([]byte(body), &attach); err != nil {
		t.Fatal(err)
	}
	return string(attach.Exit)
}

// simulationCase is a simulation of a pair that has an opportunity to simulate.
func simulationCase(kind, terms string) switchCase {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	for _, leg := range []*domain.ArbitrageLeg{&funding.Funding.Long, &funding.Funding.Short} {
		leg.Price, leg.ContractSize = dec("61000"), dec("0.001")
	}
	h := marketDataHandler(&marketDataStore{mockStore: &mockStore{arbitrages: []domain.Arbitrage{
		funding, contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second),
	}}})
	return switchCase{h: h, method: "POST", path: "/v1/arbitrage/" + kind + "/simulate",
		body: `{"symbol":"` + sizedBTC + `",` + terms + `}`, status: http.StatusOK}
}
