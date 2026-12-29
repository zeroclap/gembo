// Package privatetest runs a private adapter against canned venue replies, with
// no credentials and no network (issue #41). See README.md.
//
// It is a test helper: no binary imports it.
package privatetest

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// RecentMS in a reply file is served as the time one hour ago, in
// milliseconds: the adapters read funding history for the last 48 hours only.
const RecentMS = "1700000000000"

// recentWord matches RecentMS on its own, not inside a longer number such as an
// order id.
var recentWord = regexp.MustCompile(`\b` + RecentMS + `\b`)

// replyDir holds a venue's reply files, relative to its package directory.
const replyDir = "testdata/private"

// Request is one HTTP request the adapter sent.
type Request struct {
	Method string
	Host   string
	Path   string
	Query  url.Values
	// RawQuery is the query as it was sent, which a signature is made over.
	RawQuery string
	Body     string
}

// Form parses a form-encoded body, as Binance sends.
func (r Request) Form(t testing.TB) url.Values {
	t.Helper()
	v, err := url.ParseQuery(r.Body)
	if err != nil {
		t.Fatalf("%s %s: body is not form-encoded: %v", r.Method, r.Path, err)
	}
	return v
}

// JSON decodes a JSON body into out.
func (r Request) JSON(t testing.TB, out any) {
	t.Helper()
	if err := json.Unmarshal([]byte(r.Body), out); err != nil {
		t.Fatalf("%s %s: body is not JSON: %v: %q", r.Method, r.Path, err, r.Body)
	}
}

type reply struct {
	status int
	body   string
	lost   bool
	answer func(Request) (status int, body string)
}

// Venue answers an adapter's REST requests. A route is "METHOD host/path", such
// as "POST api.bybit.com/v5/order/create". A request with no route fails the
// test and goes nowhere.
type Venue struct {
	t testing.TB

	mu     sync.Mutex
	routes map[string]reply
	sent   []Request
	done   bool
}

// New returns a venue with no routes.
func New(t testing.TB) *Venue {
	v := &Venue{t: t, routes: map[string]reply{}}
	// CCXT can still be sending from its own goroutines when the test ends.
	t.Cleanup(func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.done = true
	})
	return v
}

func (v *Venue) set(route string, r reply) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.routes[route] = r
}

// Reply answers route with the given HTTP status and body.
func (v *Venue) Reply(route string, status int, body string) {
	v.set(route, reply{status: status, body: body})
}

// Handle answers route with what answer makes of each request, for a reply that
// depends on it, such as a page of a list. answer must not call v.
func (v *Venue) Handle(route string, answer func(Request) (status int, body string)) {
	v.set(route, reply{answer: answer})
}

// File answers route with status 200 and the named reply file.
func (v *Venue) File(route, name string) {
	v.t.Helper()
	v.Reply(route, http.StatusOK, Read(v.t, name))
}

// Recording answers route with status 200 and the named recording.
func (v *Venue) Recording(route, name string) {
	v.t.Helper()
	v.Reply(route, http.StatusOK, Recorded(v.t, name))
}

// Lose makes route take the request and drop the connection without a reply:
// the case in which an order may or may not have reached the venue.
func (v *Venue) Lose(route string) {
	v.set(route, reply{lost: true})
}

// Sent returns the requests received so far on route, oldest first. An empty
// route means every request.
func (v *Venue) Sent(route string) []Request {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []Request
	for _, r := range v.sent {
		if route == "" || route == r.Method+" "+r.Host+r.Path {
			out = append(out, r)
		}
	}
	return out
}

// Only returns the single request received on route since the last Forget.
func (v *Venue) Only(route string) Request {
	v.t.Helper()
	got := v.Sent(route)
	if len(got) != 1 {
		v.t.Fatalf("%s: sent %d times, want once", route, len(got))
	}
	return got[0]
}

// Forget drops the record of the requests received.
func (v *Venue) Forget() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent = nil
}

// RoundTrip implements http.RoundTripper.
func (v *Venue) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
		_ = req.Body.Close()
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	sent := Request{
		Method:   req.Method,
		Host:     req.URL.Host,
		Path:     req.URL.Path,
		Query:    req.URL.Query(),
		RawQuery: req.URL.RawQuery,
		Body:     string(body),
	}
	v.sent = append(v.sent, sent)
	route := req.Method + " " + req.URL.Host + req.URL.Path
	r, ok := v.routes[route]
	switch {
	case !ok:
		if !v.done {
			v.t.Errorf("privatetest: no reply for %s", route)
		}
		return nil, errors.New("privatetest: no reply for " + route)
	case r.lost:
		return nil, errors.New("privatetest: connection closed with no reply")
	case r.answer != nil:
		r.status, r.body = r.answer(sent)
	}
	return &http.Response{
		Status:     strconv.Itoa(r.status) + " " + http.StatusText(r.status),
		StatusCode: r.status,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader([]byte(r.body))),
		Request:    req,
	}, nil
}

// Install makes v the HTTP transport of a CCXT instance, such as a
// *ccxtpro.Binance. CCXT keeps its HTTP client private, so this reaches into it.
// If a CCXT upgrade moves the field, Install fails before anything is sent.
func (v *Venue) Install(api any) {
	v.t.Helper()
	f := reflect.ValueOf(api).Elem().FieldByName("httpClient")
	if !f.IsValid() || f.Type() != reflect.TypeFor[*http.Client]() || f.IsNil() {
		v.t.Fatalf("privatetest: %T has no httpClient *http.Client; CCXT changed", api)
	}
	client := (*http.Client)(f.UnsafePointer())
	client.Transport = v
}

// Read returns the named reply file with RecentMS replaced.
func Read(t testing.TB, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(replyDir, name))
	if err != nil {
		t.Fatalf("privatetest: %v", err)
	}
	recent := strconv.FormatInt(time.Now().Add(-time.Hour).UnixMilli(), 10)
	return recentWord.ReplaceAllString(string(data), recent)
}

// Recorded returns a reply the private integration test recorded, which is in
// testdata/private/recorded/<name>.json. It is put back on one line, as the venue
// sent it: the files are indented to be read, and an adapter may know an error
// reply by its text, such as `"code":-2022`.
func Recorded(t testing.TB, name string) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Compact(&out, []byte(Read(t, filepath.Join("recorded", name+".json")))); err != nil {
		t.Fatalf("privatetest: recording %s: %v", name, err)
	}
	return out.String()
}

// Encode marshals v, for replies put together in a test.
func Encode(t testing.TB, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("privatetest: %v", err)
	}
	return string(data)
}

// RawMarkets returns the venue's own market records out of a recorded
// markets.json (see venuetest.Recorder), so that an adapter loads its markets
// through CCXT's parser as it does in production.
func RawMarkets(t testing.TB, path string) []any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("privatetest: %v", err)
	}
	var recorded map[string]struct{ Info map[string]any }
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatalf("privatetest: %s: %v", path, err)
	}
	out := make([]any, 0, len(recorded))
	for _, symbol := range slices.Sorted(maps.Keys(recorded)) {
		if recorded[symbol].Info == nil {
			t.Fatalf("privatetest: %s: %s has no raw record", path, symbol)
		}
		out = append(out, recorded[symbol].Info)
	}
	return out
}
