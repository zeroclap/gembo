package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/zeroclap/gembo/internal/privatelive"
)

// reply is one of the venue's answers to a signed request, with what identifies
// the account or says what it holds taken out.
type reply struct {
	Phase   string          `json:"phase,omitempty"`
	Request string          `json:"request"`
	Status  int             `json:"status"`
	Body    json.RawMessage `json:"body"`
}

var (
	// The headers that say a request was signed: Binance's, Bybit's and OKX's.
	authHeaders = []string{"X-MBX-APIKEY", "X-BAPI-API-KEY", "OK-ACCESS-KEY"}
	// The futures trading API of each venue. CCXT also signs requests of its own
	// that list what the whole account holds; none of those is kept.
	recordedPath = regexp.MustCompile(`^/(v5/(order|position|execution)/|fapi/|api/v5/(trade|account/positions))`)
	unsafeName   = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

// recorder sits in front of a CCXT instance's HTTP transport and keeps the last
// reply to each request. It records no header and nothing that was sent but the
// query, without its signature.
type recorder struct {
	next http.RoundTripper

	mu      sync.Mutex
	replies []reply
}

// RoundTrip implements http.RoundTripper.
func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.next.RoundTrip(req)
	if err != nil || !signed(req.Header) || !recordedPath.MatchString(req.URL.Path) {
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
	// privatelive.Redact reads the endpoint out of the name, after "__".
	name := "probe__" + unsafeName.ReplaceAllString(req.Method+"_"+strings.Trim(req.URL.Path, "/"), "_")
	clean, err := privatelive.Redact(name, plain)
	if err != nil {
		clean = []byte(`"not JSON, not kept"`)
	}

	query := req.URL.Query()
	for _, k := range []string{"signature", "timestamp", "recvWindow"} {
		query.Del(k)
	}
	request := req.Method + " " + req.URL.Path
	if q := query.Encode(); q != "" {
		request += "?" + q
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	entry := reply{Request: request, Status: resp.StatusCode, Body: clean}
	if i := slices.IndexFunc(r.replies, func(x reply) bool { return x.Request == request }); i >= 0 {
		r.replies[i] = entry
	} else {
		r.replies = append(r.replies, entry)
	}
	return resp, nil
}

func signed(h http.Header) bool {
	for name := range h {
		// CCXT sets some headers without canonicalizing their names.
		if slices.ContainsFunc(authHeaders, func(a string) bool { return strings.EqualFold(name, a) }) {
			return true
		}
	}
	return false
}

// take returns what was recorded since the last take, under the given phase.
func (r *recorder) take(phase string) []reply {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.replies
	r.replies = nil
	for i := range out {
		out[i].Phase = phase
	}
	return out
}

// field reads an unexported field of the struct x points to.
func field(x any, name string) (any, error) {
	v := reflect.ValueOf(x)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return nil, fmt.Errorf("%T is not a pointer to a struct", x)
	}
	f := v.Elem().FieldByName(name)
	if !f.IsValid() || !f.CanAddr() {
		return nil, fmt.Errorf("%T has no field %q", x, name)
	}
	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Interface(), nil
}

// install puts a recorder in front of the HTTP client of a private client from
// exchanges.NewPrivateExchangeFromCredential: the guard's client, the adapter in
// it, the adapter's CCXT instance and that one's HTTP client. All are private,
// so this reaches in, as privatelive.Recorder does; a test fails if a name
// changes.
func install(client any) (*recorder, error) {
	x := client
	for _, name := range []string{"ex", "api", "httpClient"} {
		next, err := field(x, name)
		if err != nil {
			return nil, fmt.Errorf("record: %w", err)
		}
		x = next
	}
	hc, ok := x.(*http.Client)
	if !ok || hc == nil {
		return nil, errors.New("record: the CCXT instance has no *http.Client")
	}
	r := &recorder{next: hc.Transport}
	if r.next == nil {
		r.next = http.DefaultTransport
	}
	hc.Transport = r
	return r, nil
}
