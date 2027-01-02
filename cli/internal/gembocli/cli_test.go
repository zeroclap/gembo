package gembocli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWithoutCredentialsNothingIsSent(t *testing.T) {
	f := newFakeAPI(t)
	r := f.runSignedOut("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in", "auth login")
	if len(f.calls) != 0 {
		t.Fatalf("requests = %+v, want none", f.calls)
	}
}

func TestPlainHTTPIsAcceptedOnlyForThisMachine(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		wantErr bool
	}{
		{"http://localhost:8080", false},
		{"http://LOCALHOST:8080", false},
		{"http://127.0.0.1:8080", false},
		{"http://[::1]:8080", false},
		{"https://gembo.example.com", false},
		{"https://gembo.example.com/prefix/", false},
		{"http://gembo.example.com", true},
		{"http://10.0.0.5:8080", true},
		{"http://localhost.evil.example:8080", true},
		{"ftp://localhost", true},
		{"localhost:8080", true},
		{"", true},
	} {
		u, err := parseAPIURL(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseAPIURL(%q) error = %v, want error %v", tc.raw, err, tc.wantErr)
		}
		if err == nil && strings.HasSuffix(u.Path, "/") {
			t.Errorf("parseAPIURL(%q) kept a trailing slash: %q", tc.raw, u.Path)
		}
	}
}

func TestAnInsecureAddressIsRefusedBeforeAnythingIsSent(t *testing.T) {
	r := runCLI(t, "", nil, "-api", "http://gembo.example.com", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "plain http")
}

func TestARedirectIsNotFollowed(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	f := newFakeAPI(t)
	f.on("GET /v1/positions", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	})

	r := f.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "HTTP 302")
	if elsewhere.Load() != 0 {
		t.Fatal("the redirect was followed, and the token went with it")
	}
}

func TestAReplyThatIsNotTheEnvelopeIsNamedAsSuch(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>\x1b[31mbad gateway</html>"))
	})
	r := f.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "http_502", "bad gateway")
	mustNotContain(t, "stderr", r.stderr, "\x1b")

	f2 := newFakeAPI(t)
	f2.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) })
	r = f2.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not the API's")
}

func TestAnErrorListsWhatFailed(t *testing.T) {
	f := newFakeAPI(t)
	f.on("POST /v1/positions/preflight-open", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusBadRequest, "order_size_rejected", "order size rejected, no order was sent",
			ErrorDetail{Code: "min_contracts", Message: "below the minimum", Exchange: "okx"})
	})
	r := f.run("", "positions", "preflight", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "0.0001")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "order_size_rejected", "[min_contracts] below the minimum (okx)")
}

func TestUsageErrorsExit2AndSendNothing(t *testing.T) {
	f := newFakeAPI(t)
	for _, args := range [][]string{
		{},
		{"nonsense"},
		{"positions"},
		{"positions", "nonsense"},
		{"positions", "show"},
		{"positions", "show", "a", "b"},
		{"positions", "close"},
		{"positions", "list", "extra"},
		{"positions", "list", "-status", "opne"},
		{"positions", "preflight"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "bybit", "-size", "1"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "lots"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-size-type", "money"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-leverage", "-2"},
		{"positions", "preflight", "-no-such-flag"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-max-hold", "-1h"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-max-hold", "500ms", "-target-spread", "0.1"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-max-hold", "1500ms", "-target-spread", "0.1"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-max-hold", "4h"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-target-spread", "wide"},
		{"pnl"},
		{"pnl", "nonsense"},
		{"pnl", "show"},
		{"pnl", "show", "a", "b"},
		{"pnl", "show", "-no-such-flag", "a"},
		{"pnl", "summary", "extra"},
		{"pnl", "summary", "-from", "12/01/2026"},
		{"pnl", "summary", "-to", "yesterday"},
		{"pnl", "summary", "-from", "2026-12-09", "-to", "2026-12-01"},
		{"pnl", "summary", "-by", "day"},
		{"pnl", "summary", "-by", "close_reason"},
		{"pnl", "recompute", "extra"},
		{"pnl", "reconcile"},
		{"pnl", "reconcile", "a", "b"},
		{"pnl", "reconcile", "-no-such-flag", "a"},
		{"pnl", "equity", "extra"},
		{"pnl", "equity", "-from", "12/01/2026"},
		{"pnl", "equity", "-to", "yesterday"},
		{"pnl", "equity", "-from", "2026-12-09", "-to", "2026-12-01"},
		{"guard", "extra"},
		{"halt", "extra"},
		{"resume", "extra"},
		{"trading"},
		{"trading", "nonsense"},
		{"trading", "status", "extra"},
		{"trading", "pause", "extra"},
		{"trading", "resume", "-yes"},
		{"flatten", "extra"},
		{"-json", "positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1"},
		{"-json", "flatten"},
		{"exchanges", "bybit"},
		{"markets"},
		{"markets", "bybit", "BTC/USDT:USDT", "extra"},
		{"markets", "-watch", "bybit"},
		{"markets", "-limit", "-1", "bybit"},
		{"funding-rates"},
		{"funding-rates", "-symbol", "", "bybit"},
		{"tickers", "bybit", ""},
		// A flag after an argument is not read as one, so it is refused and
		// not taken for a symbol.
		{"tickers", "bybit", "-limit", "3"},
		{"tickers", "-limit", "3", "bybit", "BTC/USDT:USDT"},
		{"tickers", "-symbol", "BTC", "bybit", "BTC/USDT:USDT"},
		{"tickers", "-interval", "1s"},
		{"tickers", "-watch", "-interval", "0"},
		{"tickers", "-watch", "-interval", "-1s"},
	} {
		r := f.run("", args...)
		if r.code != 2 {
			t.Errorf("gembo %v: exit status = %d, want 2\nstderr:\n%s", args, r.code, r.stderr)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a usage error reached the API: %+v", f.calls)
	}
}

func TestHelpExitsZero(t *testing.T) {
	f := newFakeAPI(t)
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"-h"}, []string{"Usage:", "gembo [-api NAME|URL]", "-api", "-json", "-timeout", "pnl reconcile ID", "pnl equity",
			"exchanges", "markets EXCHANGE", "tickers", "funding-rates EXCHANGE", "opportunities simulate funding|spread", "-min-net-spread"}},
		{[]string{"positions", "open", "-h"}, []string{"Usage: gembo positions open [REF] [flags]", "-long-credential", "-yes", "-min-net-apr", "-min-net-spread", "the API\nis sent the minimum too"}},
		{[]string{"exchanges", "-h"}, []string{"Usage: gembo exchanges"}},
		{[]string{"markets", "-h"}, []string{"Usage: gembo markets", "-symbol", "-limit", "contract size"}},
		{[]string{"tickers", "-h"}, []string{"Usage: gembo tickers", "-watch", "-interval", "STALE"}},
		{[]string{"funding-rates", "-h"}, []string{"Usage: gembo funding-rates", "-watch", "interval"}},
		{[]string{"opportunities", "simulate", "funding", "-h"}, []string{"Usage: gembo opportunities simulate funding", "-hold", "-size-type", "sends no order"}},
		{[]string{"opportunities", "simulate", "spread", "-h"}, []string{"Usage: gembo opportunities simulate spread", "-buy", "-sell", "-target-spread"}},
		{[]string{"positions", "show", "-h"}, []string{"Usage: gembo positions show [-watch] [-interval 2s] ID", "-watch", "STALE"}},
		{[]string{"positions", "list", "-h"}, []string{"Usage: gembo positions list", "-watch", "-interval", "STALE"}},
		{[]string{"balances", "-h"}, []string{"Usage: gembo balances", "-watch", "-interval", "A watch goes on"}},
		{[]string{"opportunities", "funding", "-h"}, []string{"Usage: gembo opportunities funding", "-watch", "-interval", "STALE"}},
		{[]string{"opportunities", "spread", "-h"}, []string{"Usage: gembo opportunities spread", "-watch", "-interval", "STALE"}},
		{[]string{"pnl", "show", "-h"}, []string{"Usage: gembo pnl show ID [-fills]", "-fills", "exits 1"}},
		{[]string{"pnl", "summary", "-h"}, []string{"Usage: gembo pnl summary", "-from", "-to", "-by close-reason|venue", "nothing is estimated"}},
		{[]string{"pnl", "recompute", "-h"}, []string{"Usage: gembo pnl recompute", "asks no\nvenue"}},
		{[]string{"pnl", "reconcile", "-h"}, []string{"Usage: gembo pnl reconcile ID [-entries]", "-entries", "tolerance"}},
		{[]string{"pnl", "equity", "-h"}, []string{"Usage: gembo pnl equity", "-from", "-to", "-entries", "unexplained"}},
		{[]string{"flatten", "-h"}, []string{"Usage: gembo flatten [-yes]", "does not pause"}},
		{[]string{"guard", "-h"}, []string{"Usage: gembo guard", "-watch", "-interval", "STALE"}},
		{[]string{"halt", "-h"}, []string{"Usage: gembo halt", "-reason"}},
	} {
		r := f.run("", tc.args...)
		if r.code != 0 {
			t.Errorf("gembo %v: exit status = %d, want 0", tc.args, r.code)
		}
		mustContain(t, strings.Join(tc.args, " ")+" help", r.stderr, tc.want...)
	}
	r := f.run("", "help")
	wantCode(t, r, 0)
	mustContain(t, "help", r.stdout, "positions open")
	if len(f.calls) != 0 {
		t.Fatalf("help reached the API: %+v", f.calls)
	}
}

func TestPositionIDsCannotEscapeTheirPath(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/positions/{id}", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "position "+r.PathValue("id")+" not found")
	})
	for id, wantURI := range map[string]string{
		"../account/credentials": "/v1/positions/..%2Faccount%2Fcredentials",
		"pos-BTC/USDT:USDT":      "/v1/positions/pos-BTC%2FUSDT:USDT",
		"a b?c#d%e":              "/v1/positions/a%20b%3Fc%23d%25e",
	} {
		before := len(f.asked())
		r := f.run("", "positions", "show", id)
		wantCode(t, r, 1)
		got := f.asked()[before:]
		if len(got) == 0 || got[0].Path != wantURI {
			t.Errorf("show %q requested %+v, want %s", id, got, wantURI)
		}
		// The handler sees the ID whole, not a different route.
		mustContain(t, "stderr", r.stderr, "position "+id+" not found")
	}
}

// An API behind a path prefix, as a reverse proxy serves it, keeps its prefix.
func TestAPIAddressWithAPathPrefixKeepsIt(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /gembo/v1/positions", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, []any{}) })
	prefixed := f.srv.URL + "/gembo/"
	r := runCLI(t, "", map[string]string{envConfigDir: signedInDir(t, prefixed)}, "-api", prefixed, "positions", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "no positions")
}

func TestCleanReplacesControlAndFormattingCharacters(t *testing.T) {
	got := clean("a\x1b[31mred\x1b[0m\nnext\u202eevil\ttab ok é")
	if strings.ContainsAny(got, "\x1b\n\t\u202e") {
		t.Fatalf("clean left a control character: %q", got)
	}
	mustContain(t, "clean", got, "red", "next", "ok é")
}

// brokenPipe is a stdout that was closed by whatever it was piped to.
type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAResultThatCannotBeWrittenIsNotASuccess(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions", http.StatusOK, []any{})

	var stderr bytes.Buffer
	env := map[string]string{envConfigDir: signedInDir(t, f.srv.URL)}
	code := Run(context.Background(), f.against("positions", "list"), Process{
		Stdin:  strings.NewReader(""),
		Stdout: brokenPipe{},
		Stderr: &stderr,
		Getenv: func(k string) string { return env[k] },
	})
	if code != 1 {
		t.Fatalf("exit status = %d, want 1", code)
	}
	mustContain(t, "stderr", stderr.String(), "write output", "broken pipe")
}
