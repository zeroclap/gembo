package privatelive

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/zeroclap/gembo/internal/ciaccounts"
)

// recordingPrefix starts a line that holds one recorded reply.
const recordingPrefix = "recording "

// authHeaders are the headers that say a request was signed: Binance's, Bybit's,
// OKX's and WhiteBIT's. Only replies to signed requests are recorded; the public
// ones are recorded by the public integration tests.
var authHeaders = []string{"X-MBX-APIKEY", "X-BAPI-API-KEY", "OK-ACCESS-KEY", "X-TXC-APIKEY"}

// asterHost is Aster's futures API. It takes no header: a signed request holds
// its signature in the query or in the form body.
const asterHost = "fapi.asterdex.com"

// hyperliquidHost has two paths: /exchange, for signed actions, and /info, for
// everything that is read. What is read of an account is asked for by its address
// and is not signed; the type in the body says what it is.
const hyperliquidHost = "api.hyperliquid.xyz"

// hyperliquidKinds are the requests on Hyperliquid whose replies are kept: what
// the parser tests need and no more. What an account holds outside its positions,
// and what it was paid in and out, is not recorded.
var hyperliquidKinds = []string{
	"order", "updateLeverage", "updateIsolatedMargin",
	"orderStatus", "userFillsByTime", "userFunding", "clearinghouseState",
}

// Private reports whether req asks a venue for something of the account's own, or
// to act for it, and names what: the method and the path, and on Hyperliquid the
// type of the request too. It leaves the request's body as it was.
func Private(req *http.Request) (endpoint string, ok bool) {
	endpoint = req.Method + "_" + strings.Trim(req.URL.Path, "/")
	if req.URL.Host != hyperliquidHost {
		return endpoint, signed(req)
	}
	var sent struct {
		Type   string `json:"type"`
		User   string `json:"user"`
		Action struct {
			Type string `json:"type"`
		} `json:"action"`
	}
	if json.Unmarshal(readBody(req), &sent) != nil {
		return endpoint, false
	}
	kind := sent.Type
	if sent.Action.Type != "" {
		kind = sent.Action.Type
	}
	return endpoint + "_" + kind, (sent.User != "" || sent.Action.Type != "") && slices.Contains(hyperliquidKinds, kind)
}

// readBody reads a request's body and puts it back.
func readBody(req *http.Request) []byte {
	if req.Body == nil {
		return nil
	}
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	return body
}

// signed reports whether req is a signed request to a venue other than
// Hyperliquid.
func signed(req *http.Request) bool {
	// CCXT sets some headers without canonicalizing their names.
	for name := range req.Header {
		if slices.ContainsFunc(authHeaders, func(h string) bool { return strings.EqualFold(name, h) }) {
			return true
		}
	}
	if req.URL.Host != asterHost {
		return false
	}
	if req.URL.Query().Has("signature") {
		return true
	}
	return bytes.Contains(readBody(req), []byte("signature="))
}

// recordedPath is the futures trading API of each venue, which is what the
// adapters call. CCXT also signs requests of its own, to wallet, asset and user
// endpoints that list what the whole account holds: none of those is recorded,
// and neither is WhiteBIT's history of transfers or the token of its stream.
var recordedPath = regexp.MustCompile(`^/(v5/(order|position|execution|account)/|fapi/|api/v5/(trade|account)/|api/v4/(order/|orders$|trade-account/|collateral-account/)|(exchange|info)$)`)

// Recorder keeps the venue's replies to the signed trading requests of a run,
// the last one for each check, method and path. It records bodies only: no URL
// query, no header, nothing that was sent.
type Recorder struct {
	next http.RoundTripper

	mu      sync.Mutex
	step    string
	replies map[string][]byte
}

// Install puts the recorder in front of the HTTP transport of a CCXT instance.
// CCXT keeps its HTTP client private, so this reaches into it, as
// privatetest.Venue.Install does.
func (r *Recorder) Install(api any) error {
	v := reflect.ValueOf(api)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("record: %T is not a CCXT instance", api)
	}
	f := v.Elem().FieldByName("httpClient")
	if !f.IsValid() || f.Type() != reflect.TypeFor[*http.Client]() || f.IsNil() {
		return fmt.Errorf("record: %T has no httpClient *http.Client; CCXT changed", api)
	}
	client := (*http.Client)(f.UnsafePointer())
	if r.next = client.Transport; r.next == nil {
		r.next = http.DefaultTransport
	}
	client.Transport = r
	return nil
}

// Step names the check that the replies from now on belong to.
func (r *Recorder) Step(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.step = name
}

// RoundTrip implements http.RoundTripper.
func (r *Recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	endpoint, private := Private(req)
	resp, err := r.next.RoundTrip(req)
	if err != nil || !private || !recordedPath.MatchString(req.URL.Path) {
		return resp, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("record: read reply: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))

	plain := body
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		if z, zerr := gzip.NewReader(bytes.NewReader(body)); zerr == nil {
			if p, zerr := io.ReadAll(z); zerr == nil {
				plain = p
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.replies == nil {
		r.replies = map[string][]byte{}
	}
	r.replies[replyName(r.step, endpoint)] = plain
	return resp, nil
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func replyName(step, endpoint string) string {
	return unsafeName.ReplaceAllString(step+"__"+endpoint, "_")
}

// Write prints each recorded reply, redacted, as one line:
// "recording <venue> <name> <gzipped JSON in base64>". A reply that cannot be
// redacted is not printed, and one that holds any of secrets after redaction
// stops the writing with an error.
func (r *Recorder) Write(w io.Writer, venue string, secrets ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range slices.Sorted(maps.Keys(r.replies)) {
		clean, err := Redact(name, r.replies[name])
		if err != nil {
			continue // not JSON: nothing a parser test could use
		}
		for _, s := range secrets {
			if s != "" && bytes.Contains(clean, []byte(s)) {
				return fmt.Errorf("record: %s still holds a key after redaction; nothing more is written", name)
			}
		}
		var packed bytes.Buffer
		z := gzip.NewWriter(&packed)
		if _, err := z.Write(clean); err != nil {
			return fmt.Errorf("record: pack %s: %w", name, err)
		}
		if err := z.Close(); err != nil {
			return fmt.Errorf("record: pack %s: %w", name, err)
		}
		if _, err := fmt.Fprintf(w, "%s%s %s %s\n", recordingPrefix, venue, name,
			base64.StdEncoding.EncodeToString(packed.Bytes())); err != nil {
			return fmt.Errorf("record: write %s: %w", name, err)
		}
	}
	return nil
}

var (
	// The balance endpoints: Bybit's wallet balance, OKX's balance, Binance's
	// account and balance, and WhiteBIT's summary and balances. Every number in
	// their replies is redacted.
	balanceReply = regexp.MustCompile(`(wallet-balance|_api_v5_account_balance$|_fapi_v\d_(account|balance)$|_api_v4_collateral-account_(summary|balance|balance-summary)$)`)
	// Fields that identify the account or a key, wherever they are.
	identityField = regexp.MustCompile(`(?i)(uid$|userid|accountid|acctid|subacct|apikey|secret|passphrase|password|listenkey|token|email|label|note|^ips?$|alias)`)
	// Fields that say how much the account holds.
	holdingField = regexp.MustCompile(`(?i)(bal|equity|wallet|avail|cash|withdraw|^free|locked|frozen|^eq|eqUsd|totalmargin|totalinitial|totalmaint|marginsummary|rawusd)`)
	// Bybit builds the ID of a transaction log row from the account's UID:
	// "<uid>_<symbol>_<number>".
	uidInID = regexp.MustCompile(`^\d+((?:_[A-Z0-9-]+)(?:_\d+)+)$`)
	// A wallet's address, which on Aster and Hyperliquid is what names the account,
	// and the hash of a transaction on their chains, which Aster's order reply
	// (newChainData) and Hyperliquid's fills carry and which may lead back to it.
	onChain = regexp.MustCompile(`0x(?:[0-9a-fA-F]{64}|[0-9a-fA-F]{40})\b`)
)

// Redact replaces, in a venue's JSON reply, what identifies the account or says
// how much it holds: no account ID, key or balance is recorded (issue #73). A
// number becomes "1", other text "redacted". name is the recording's, which
// holds the endpoint.
func Redact(name string, body []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("redact %s: %w", name, err)
	}
	// The endpoint, not the check that called it.
	_, endpoint, _ := strings.Cut(name, "__")
	v = redact(v, balanceReply.MatchString(endpoint), false)
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("redact %s: %w", name, err)
	}
	return append(out, '\n'), nil
}

// envelopeField are the fields of a reply that a parser test needs as they were:
// those that say how the call went, and what one ledger row changed (Bybit's
// cashFlow, OKX's balChg and posBalChg), which is not what the account holds,
// for all that the names say "cash" and "bal".
var envelopeField = regexp.MustCompile(`^(code|retCode|sCode|retMsg|msg|sMsg|time|ts|inTime|outTime|updateTime|uTime|cTime|cashFlow|balChg|posBalChg)$`)

// redact walks a reply. numbers says to replace every number; all says to
// replace every value, as inside a field that is redacted.
func redact(v any, numbers, all bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			switch {
			case k == "nextPageCursor":
				// A string of the venue's own that can hold anything. Empty means
				// there is no next page.
				out[k] = ""
			case !all && k == "feeToken":
				// The coin a Hyperliquid fee was paid in, not a token that signs in.
				out[k] = redact(val, numbers, false)
			case all || identityField.MatchString(k):
				out[k] = redact(val, numbers, true)
			case numbers && k == "updateTime":
				// When a balance last changed dates the account's deposits and
				// transfers.
				out[k] = redact(val, numbers, false)
			case envelopeField.MatchString(k):
				out[k] = redact(val, false, false)
			case holdingField.MatchString(k):
				out[k] = redact(val, numbers, true)
			default:
				out[k] = redact(val, numbers, false)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = redact(val, numbers, all)
		}
		return out
	case string:
		_, err := strconv.ParseFloat(x, 64)
		switch {
		case x == "":
			return x
		case err == nil && (all || numbers):
			return "1"
		case all:
			return "redacted"
		}
		return uidInID.ReplaceAllString(onChain.ReplaceAllString(x, "redacted"), "1$1")
	case json.Number:
		if all || numbers {
			return json.Number("1")
		}
		return x
	}
	return v
}

var recordingName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)

// Extract reads a run's log and writes each recording in it to
// <backend>/internal/exchanges/<venue>/testdata/private/recorded/<name>.json,
// and reports how many it wrote.
func Extract(log io.Reader, backend string) (int, error) {
	n := 0
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for lines.Scan() {
		rest, ok := strings.CutPrefix(lines.Text(), recordingPrefix)
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 3 || !ciaccounts.Known(fields[0]) || !recordingName.MatchString(fields[1]) {
			return n, errors.New("extract: a recording line is not well formed")
		}
		packed, err := base64.StdEncoding.DecodeString(fields[2])
		if err != nil {
			return n, fmt.Errorf("extract %s: %w", fields[1], err)
		}
		z, err := gzip.NewReader(bytes.NewReader(packed))
		if err != nil {
			return n, fmt.Errorf("extract %s: %w", fields[1], err)
		}
		body, err := io.ReadAll(z)
		if err != nil {
			return n, fmt.Errorf("extract %s: %w", fields[1], err)
		}
		dir := filepath.Join(backend, "internal", "exchanges", fields[0], "testdata", "private", "recorded")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return n, fmt.Errorf("extract %s: %w", fields[1], err)
		}
		if err := os.WriteFile(filepath.Join(dir, fields[1]+".json"), body, 0o644); err != nil {
			return n, fmt.Errorf("extract %s: %w", fields[1], err)
		}
		n++
	}
	if err := lines.Err(); err != nil {
		return n, fmt.Errorf("extract: %w", err)
	}
	return n, nil
}
