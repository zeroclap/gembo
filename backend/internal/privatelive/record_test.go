package privatelive

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

func TestRedactHidesBalancesAndAccountIDs(t *testing.T) {
	for _, tc := range []struct {
		name, body   string
		gone, stayed []string
	}{
		{
			name:   "FetchBalance__GET_v5_account_wallet-balance",
			body:   `{"retCode":0,"result":{"list":[{"totalEquity":"123.45","accountType":"UNIFIED","coin":[{"coin":"USDT","walletBalance":"98.76","usdValue":"98.70"}]}]}}`,
			gone:   []string{"123.45", "98.76", "98.70"},
			stayed: []string{`"retCode": 0`, `"coin": "USDT"`},
		},
		{
			name:   "FetchOrder_by_id__GET_v5_order_realtime",
			body:   `{"retCode":0,"result":{"list":[{"orderId":"abc-1","price":"0.12345","qty":"50","uid":"55501234","userId":99887766,"cashBalance":"77.7"}]}}`,
			gone:   []string{"55501234", "99887766", "77.7"},
			stayed: []string{"abc-1", "0.12345", `"qty": "50"`},
		},
		{
			name: "FetchLedger__GET_v5_account_transaction-log",
			body: `{"retCode":0,"result":{"nextPageCursor":"1796888701161%3A239000000","list":[{"id":"123456789_DOGEUSDT_306175861285_0","cashFlow":"-0.00154","cashBalance":"77.7"},` +
				`{"id":"123456789_DOGEUSDT_161440249321","orderId":"0be514ed-8a41"}]}}`,
			gone:   []string{"123456789", "77.7", "239000000"},
			stayed: []string{`"id": "1_DOGEUSDT_306175861285_0"`, `"id": "1_DOGEUSDT_161440249321"`, "-0.00154", "0be514ed-8a41"},
		},
		{
			name:   "FetchPosition_open__GET_api_v5_account_positions",
			body:   `{"code":"0","data":[{"instId":"DOGE-USDT-SWAP","pos":"50","avgPx":"0.12345","availEq":"41.41","acctId":"314159"}]}`,
			gone:   []string{"41.41", "314159"},
			stayed: []string{"DOGE-USDT-SWAP", `"code": "0"`, `"pos": "50"`, "0.12345"},
		},
		{
			name:   "FetchBalance__GET_api_v5_account_balance",
			body:   `{"code":"0","data":[{"details":[{"ccy":"USDT","frozenAmt":"12.12"}]}]}`,
			gone:   []string{"12.12"},
			stayed: []string{`"ccy": "USDT"`},
		},
		{
			name:   "FetchLedger__GET_api_v5_account_bills",
			body:   `{"code":"0","data":[{"bal":"98.76","balChg":"-2.7601","posBal":"55.5","posBalChg":"2.7573"}]}`,
			gone:   []string{"98.76", "55.5"},
			stayed: []string{`"balChg": "-2.7601"`, `"posBalChg": "2.7573"`},
		},
		{
			name:   "FetchBalance__GET_fapi_v3_account",
			body:   `{"assets":[{"asset":"USDT","maxAmount":"13.13"}]}`,
			gone:   []string{"13.13"},
			stayed: []string{`"asset": "USDT"`},
		},
		{
			name:   "FetchBalance__GET_fapi_v3_balance",
			body:   `[{"asset":"USDT","balance":"14.14","updateTime":1700000000123}]`,
			gone:   []string{"14.14", "1700000000123"},
			stayed: []string{`"asset": "USDT"`},
		},
		{
			name: "CreateOrder_market__POST_fapi_v3_order",
			body: `{"orderId":7,"updateTime":1700000000123,"from":"0x1111111111111111111111111111111111111111",` +
				`"newChainData":{"hash":"0x2222222222222222222222222222222222222222222222222222222222222222"}}`,
			gone:   []string{"0x1111", "0x2222"},
			stayed: []string{`"orderId": 7`, `"updateTime": 1700000000123`, `"hash": "redacted"`},
		},
		{
			name:   "FetchBalance__POST_api_v4_collateral-account_balance-summary",
			body:   `[{"asset":"USDT","balance":"15.15","availableWithBorrow":"16.16"}]`,
			gone:   []string{"15.15", "16.16"},
			stayed: []string{`"asset": "USDT"`},
		},
		{
			name:   "SetMarginMode__POST_api_v4_collateral-account_summary",
			body:   `{"equity":"17.17","leverage":2,"marginFraction":"18.18"}`,
			gone:   []string{"17.17", "18.18"},
			stayed: []string{`"leverage": 1`},
		},
	} {
		got, err := Redact(tc.name, []byte(tc.body))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for _, s := range tc.gone {
			if bytes.Contains(got, []byte(s)) {
				t.Errorf("%s: %q is still there:\n%s", tc.name, s, got)
			}
		}
		for _, s := range tc.stayed {
			if !bytes.Contains(got, []byte(s)) {
				t.Errorf("%s: %q is gone:\n%s", tc.name, s, got)
			}
		}
	}
}

type answer string

func (a answer) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(a)))}, nil
}

func TestRecorderKeepsSignedRepliesAndTheyExtract(t *testing.T) {
	rec := &Recorder{next: answer(`{"orderId":"abc-1"}`)}
	rec.Step("CreateOrder_market")
	send := func(url, header string) {
		req, err := http.NewRequest(http.MethodPost, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if header != "" {
			req.Header[header] = []string{"the-key"}
		}
		resp, err := rec.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil || string(body) != `{"orderId":"abc-1"}` {
			t.Fatalf("the reply did not get through: %q, %v", body, err)
		}
	}
	send("https://api.bybit.com/v5/order/create?signature=zzz", "X-BAPI-API-KEY")
	send("https://api.bybit.com/v5/market/tickers", "")
	// Signed by CCXT of its own accord, and they list what the account holds.
	send("https://api.binance.com/sapi/v1/capital/config/getall", "X-MBX-APIKEY")
	send("https://api.bybit.com/v5/asset/coin/query-info", "X-BAPI-API-KEY")
	send("https://www.okx.com/api/v5/asset/currencies", "OK-ACCESS-KEY")

	var log bytes.Buffer
	log.WriteString("result bybit CreateOrder_market pass\n")
	if err := rec.Write(&log, "bybit", "the-key"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	n, err := Extract(&log, dir)
	if err != nil || n != 1 {
		t.Fatalf("extracted %d, %v, want the one signed reply", n, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "internal/exchanges/bybit/testdata/private/recorded/CreateOrder_market__POST_v5_order_create.json"))
	if err != nil || !bytes.Contains(got, []byte("abc-1")) {
		t.Fatalf("recording: %q, %v", got, err)
	}
}

// Aster signs in the query or the form body and names the account by its
// wallet's address, which no recording keeps (issue #243).
func TestRecorderKnowsAsterSignedRequests(t *testing.T) {
	for name, tc := range map[string]struct {
		method, url, body string
		want              bool
	}{
		"a signed read":   {http.MethodGet, "https://fapi.asterdex.com/fapi/v3/balance?user=0x1&signature=ab", "", true},
		"a signed order":  {http.MethodPost, "https://fapi.asterdex.com/fapi/v3/order", "symbol=BTCUSDT&signature=ab", true},
		"a public read":   {http.MethodGet, "https://fapi.asterdex.com/fapi/v3/ticker/24hr", "", false},
		"another venue's": {http.MethodGet, "https://fapi.binance.com/fapi/v1/time?signature=ab", "", false},
	} {
		req, err := http.NewRequest(tc.method, tc.url, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		if _, got := Private(req); got != tc.want {
			t.Errorf("%s: signed = %v, want %v", name, got, tc.want)
		}
		sent, err := io.ReadAll(req.Body)
		if err != nil || string(sent) != tc.body {
			t.Errorf("%s: the body to be sent became %q, %v", name, sent, err)
		}
	}

	const address = "0x52908400098527886E0F7030069857D2E4169EE7"
	got, err := Redact("s__GET_fapi_v3_balance",
		[]byte(`[{"asset":"USDT","balance":"20.5","owner":"`+address+`","note":"from `+address+`"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(got, []byte(address)) || bytes.Contains(got, []byte("20.5")) {
		t.Errorf("still there:\n%s", got)
	}
}

// Hyperliquid has one path for all it serves, public and private, and no
// signature on a read, so the request's body says what it is (issue #246).
func TestRecorderKnowsHyperliquidsRequests(t *testing.T) {
	const address = "0x52908400098527886e0f7030069857d2e4169ee7"
	for body, want := range map[string]string{
		`{"type":"clearinghouseState","user":"` + address + `"}`:          "POST_info_clearinghouseState",
		`{"type":"orderStatus","user":"` + address + `","oid":1}`:         "POST_info_orderStatus",
		`{"type":"userNonFundingLedgerUpdates","user":"` + address + `"}`: "",
		`{"type":"spotClearinghouseState","user":"` + address + `"}`:      "",
		`{"type":"metaAndAssetCtxs"}`:                                     "",
		`{"type":"l2Book","coin":"BTC"}`:                                  "",
		`not JSON`:                                                        "",
	} {
		req, err := http.NewRequest(http.MethodPost, "https://api.hyperliquid.xyz/info", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		endpoint, ok := Private(req)
		if ok != (want != "") || (ok && endpoint != want) {
			t.Errorf("%s: %q, %v, want %q", body, endpoint, ok, want)
		}
		if sent, err := io.ReadAll(req.Body); err != nil || string(sent) != body {
			t.Errorf("the body to be sent became %q, %v", sent, err)
		}
	}
	req, err := http.NewRequest(http.MethodPost, "https://api.hyperliquid.xyz/exchange",
		strings.NewReader(`{"action":{"type":"order"},"nonce":1,"signature":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if endpoint, ok := Private(req); !ok || endpoint != "POST_exchange_order" {
		t.Errorf("an order: %q, %v", endpoint, ok)
	}

	got, err := Redact("s__POST_info_clearinghouseState", []byte(`{"marginSummary":{"accountValue":"61.23","totalRawUsd":"51.51"},`+
		`"withdrawable":"41.41","assetPositions":[{"position":{"coin":"BTC","szi":"0.01","entryPx":"95000.0",`+
		`"leverage":{"type":"isolated","value":2,"rawUsd":"-71.71"}}}],"user":"`+address+`","feeToken":"USDC"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"61.23", "51.51", "41.41", "71.71", address} {
		if bytes.Contains(got, []byte(gone)) {
			t.Errorf("%s is still there:\n%s", gone, got)
		}
	}
	for _, kept := range []string{`"BTC"`, `"0.01"`, `"95000.0"`, `"USDC"`} {
		if !bytes.Contains(got, []byte(kept)) {
			t.Errorf("%s is gone:\n%s", kept, got)
		}
	}
}

func TestRecorderWritesNothingThatHoldsAKey(t *testing.T) {
	rec := &Recorder{replies: map[string][]byte{"s__GET_x": []byte(`{"echo":"the-secret"}`)}}
	var out bytes.Buffer
	if err := rec.Write(&out, "bybit", "the-secret"); err == nil || out.Len() != 0 {
		t.Fatalf("wrote %q, err %v", out.String(), err)
	}
}

func TestExtractRefusesAPathInARecordingName(t *testing.T) {
	if _, err := Extract(strings.NewReader("recording bybit ../../x aaaa\n"), t.TempDir()); err == nil {
		t.Fatal("a name with a path in it was accepted")
	}
}

// Every private call of WhiteBIT is a POST under /api/v4 with its key in a
// header (issue #337). What the account moved between its wallets and the token
// of its stream are not kept.
func TestRecorderKnowsWhiteBITRequests(t *testing.T) {
	rec := &Recorder{next: answer(`{}`)}
	rec.Step("check")
	for _, path := range []string{
		"order/collateral/market", "orders", "trade-account/executed-history",
		"collateral-account/positions/open", "main-account/transfer/history", "profile/websocket_token",
	} {
		req, err := http.NewRequest(http.MethodPost, "https://whitebit.com/api/v4/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-TXC-APIKEY", "the-key")
		resp, err := rec.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	want := []string{
		"check__POST_api_v4_collateral-account_positions_open",
		"check__POST_api_v4_order_collateral_market",
		"check__POST_api_v4_orders",
		"check__POST_api_v4_trade-account_executed-history",
	}
	if got := slices.Sorted(maps.Keys(rec.replies)); !slices.Equal(got, want) {
		t.Errorf("recorded %v, want %v", got, want)
	}
}

// A CCXT upgrade that moves the HTTP client fails here, not on the job.
func TestRecorderInstallsOnEveryVenue(t *testing.T) {
	for _, api := range []any{ccxtpro.NewAster(nil), ccxtpro.NewBybit(nil), ccxtpro.NewBinance(nil), ccxtpro.NewHyperliquid(nil), ccxtpro.NewOkx(nil)} {
		if err := (&Recorder{}).Install(api); err != nil {
			t.Error(err)
		}
	}
}
