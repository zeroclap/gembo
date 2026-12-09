package okx

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

// What OKX reads from a signed request must arrive as text and match the
// signature (issue #72). The requests go through CCXT to a local server, so this
// checks the headers as sent.
func TestSignedRequestHeaders(t *testing.T) {
	const key, secret, passphrase = "test-key", "test-secret", "test-passphrase"
	const (
		balance   = "GET /api/v5/account/balance"
		positions = "GET /api/v5/account/positions"
		order     = "POST /api/v5/trade/batch-orders"
	)

	var (
		mu     sync.Mutex
		signed = map[string]bool{}
	)
	instruments := recordedInstruments(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + r.URL.Path
		if r.URL.Path == "/api/v5/public/instruments" {
			_, _ = w.Write(instruments)
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("%s: read body: %v", route, err)
		}
		if got := r.Header.Get("OK-ACCESS-KEY"); got != key {
			t.Errorf("%s: OK-ACCESS-KEY = %q", route, got)
		}
		if got := r.Header.Get("OK-ACCESS-PASSPHRASE"); got != passphrase {
			t.Errorf("%s: OK-ACCESS-PASSPHRASE = %q", route, got)
		}
		timestamp := r.Header.Get("OK-ACCESS-TIMESTAMP")
		if sent, err := time.Parse("2006-01-02T15:04:05.000Z", timestamp); err != nil {
			t.Errorf("%s: OK-ACCESS-TIMESTAMP = %q, not a time", route, timestamp)
		} else if age := time.Since(sent).Abs(); age > time.Minute {
			t.Errorf("%s: OK-ACCESS-TIMESTAMP is %v off", route, age)
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(timestamp + r.Method + r.URL.RequestURI() + string(body)))
		if want := base64.StdEncoding.EncodeToString(mac.Sum(nil)); r.Header.Get("OK-ACCESS-SIGN") != want {
			t.Errorf("%s: OK-ACCESS-SIGN does not sign what was sent", route)
		}

		mu.Lock()
		signed[route] = true
		mu.Unlock()

		reply := `{"code":"0","msg":"","data":[]}`
		if route == order {
			reply = `{"code":"0","msg":"","data":[{"ordId":"1","sCode":"0","sMsg":""}]}`
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(server.Close)

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithAPIKey(key), WithSecret(secret), WithPassphrase(passphrase))
	c.api.Urls["api"].(map[string]any)["rest"] = server.URL
	t.Cleanup(func() { c.api.Close() })

	ctx := context.Background()
	if _, err := c.FetchBalance(ctx); err != nil {
		t.Errorf("FetchBalance: %v", err)
	}
	// The replies to these two are too thin to say whether the calls succeed;
	// only what they sent is checked.
	_, _ = c.FetchPosition(ctx, "BTC/USDT:USDT")
	_, _ = c.CreateMarketOrder(ctx, "BTC/USDT:USDT", domain.OrderSideBuy, 0.01, clientorder.ID("pos", "long", "open", 1))

	mu.Lock()
	defer mu.Unlock()
	for _, route := range []string{balance, positions, order} {
		if !signed[route] {
			t.Errorf("%s was not sent; signed requests: %v", route, slices.Sorted(maps.Keys(signed)))
		}
	}
}

// recordedInstruments is OKX's instruments reply, built from the venue's own
// records in the recorded markets.
func recordedInstruments(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/fixtures/markets.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string]struct{ Info map[string]any }
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	for _, market := range recorded {
		records = append(records, market.Info)
	}
	reply, err := json.Marshal(map[string]any{"code": "0", "msg": "", "data": records})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}
