package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"runtime/debug"
	"strings"
	"time"
)

const (
	// maxResponseBytes bounds what one reply may hold, so that a wrong address
	// that answers with something endless cannot fill the terminal or memory.
	maxResponseBytes = 8 << 20
	// maxErrorBody is how much of a reply that is not the API's envelope is quoted.
	maxErrorBody = 200
)

// ErrorDetail is one item of an API error that lists what failed, in the shape
// the open preflight uses.
type ErrorDetail struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Exchange string `json:"exchange,omitempty"`
	Field    string `json:"field,omitempty"`
	// What the API read and what the request requires of it, for a refused offer.
	Have string `json:"have,omitempty"`
	Want string `json:"want,omitempty"`
}

// APIError is an answer of the API that is not a success.
type APIError struct {
	Status  int
	Code    string
	Message string
	Details []ErrorDetail
}

func (e *APIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "api %s (HTTP %d): %s", e.Code, e.Status, clean(e.Message))
	for _, d := range e.Details {
		b.WriteString("\n  - ")
		b.WriteString(describeItem(d))
	}
	return b.String()
}

// userAgent names a program and its build to the API, which keeps it, cut short,
// on the events of a deal.
func userAgent(program string) string { return program + "/" + buildVersion() }

// buildVersion is the version of this build: the module's, when it was built as
// a dependency or from a tag, else the revision it was built from.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 12 {
			return s.Value[:12]
		}
	}
	return "dev"
}

// apiClient is a thin client of the REST API. It holds no state but the token,
// and it reaches nothing but the API.
type apiClient struct {
	base  *url.URL
	token string
	// agent is the User-Agent of every request.
	agent string
	http  *http.Client
}

// parseAPIURL checks the address of the API. A token or password is sent to it,
// so plain http is accepted for this machine only: anything else is reached
// over https, or through a tunnel to localhost.
func parseAPIURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("parse api address: %w", err)
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("api address %q must be http(s)://host[:port]", raw)
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return nil, fmt.Errorf("refusing to send credentials over plain http to %q: use https, or a tunnel to localhost", u.Host)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery, u.Fragment = "", ""
	return u, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// newClient is a client of the API at base, naming this program.
func (a *app) newClient(base *url.URL) *apiClient {
	return newClient(base, a.timeout, userAgent(a.prog.name))
}

func newClient(base *url.URL, timeout time.Duration, agent string) *apiClient {
	return &apiClient{
		base:  base,
		agent: agent,
		http: &http.Client{
			Timeout: timeout,
			// A redirect would carry the request, and with it the question of
			// where the token may go, somewhere the operator did not name.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type envelope struct {
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code    string        `json:"code"`
		Message string        `json:"message"`
		Details []ErrorDetail `json:"details"`
	} `json:"error"`
	TS string `json:"ts"`
	// Next is where the page after this one starts, on a route that is read by
	// pages; it is empty on the last page and on every other route.
	Next string `json:"next"`
}

// apiReply is what the API answered with when it succeeded.
type apiReply struct {
	data json.RawMessage
	// at is the API's time of the reply, by its own clock: zero when the reply
	// states none.
	at time.Time
	// next is the cursor of the next page of a read by pages, empty on the last.
	next string
}

// call sends one request and returns the data of the reply's envelope. in, when
// not nil, is the JSON body. Any answer but a success is an *APIError. A delete
// that the API answers with no content returns no data.
func (c *apiClient) call(ctx context.Context, method, path string, query url.Values, in any) (json.RawMessage, error) {
	data, _, err := c.callAt(ctx, method, path, query, in)
	return data, err
}

// callAt is call with the time the API gave its reply, by its own clock. The
// time is zero when the reply states none.
func (c *apiClient) callAt(ctx context.Context, method, path string, query url.Values, in any) (json.RawMessage, time.Time, error) {
	r, err := c.callReply(ctx, method, path, query, in)
	return r.data, r.at, err
}

// callReply is call with all that a successful reply holds: the time the API
// gave it, and the cursor of the next page when the route is read by pages. No
// reply may hold more than maxResponseBytes, a list of opportunities included:
// it is read a page at a time.
func (c *apiClient) callReply(ctx context.Context, method, path string, query url.Values, in any) (apiReply, error) {
	const limit = maxResponseBytes
	var none apiReply
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return none, fmt.Errorf("encode %s %s body: %w", method, path, err)
		}
		body = bytes.NewReader(b)
	}
	// path is already escaped, so that an ID with a "/" in it stays one segment.
	// url.URL keeps the decoded form in Path and the encoded one in RawPath, and
	// writes RawPath when the two agree.
	u := *c.base
	escaped := c.base.EscapedPath() + path
	decoded, err := url.PathUnescape(escaped)
	if err != nil {
		return none, fmt.Errorf("build %s %s request: %w", method, path, err)
	}
	u.Path, u.RawPath = decoded, escaped
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return none, fmt.Errorf("build %s %s request: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.agent)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return none, fmt.Errorf("send %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return none, fmt.Errorf("read %s %s reply: %w", method, path, err)
	}
	if int64(len(raw)) > limit {
		return none, fmt.Errorf("read %s %s reply: more than %d bytes", method, path, limit)
	}

	var env envelope
	parsed := json.Unmarshal(raw, &env) == nil && (env.Data != nil || env.Error != nil)
	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	switch {
	case parsed && env.Error != nil:
		return none, &APIError{Status: resp.StatusCode, Code: env.Error.Code, Message: env.Error.Message, Details: env.Error.Details}
	case !success:
		// Not the API's own answer: a proxy, or another service at that address.
		return none, &APIError{Status: resp.StatusCode, Code: fmt.Sprintf("http_%d", resp.StatusCode), Message: quote(raw)}
	case method == http.MethodDelete && resp.StatusCode == http.StatusNoContent:
		return none, nil
	case !parsed:
		return none, fmt.Errorf("%s %s: the reply is not the API's {data, error, ts} envelope: %s", method, path, quote(raw))
	}
	at, err := time.Parse(time.RFC3339, env.TS)
	if err != nil {
		// No command needs the time to go ahead; one that needs it to say how
		// old something is says that it cannot.
		at = time.Time{}
	}
	return apiReply{data: env.Data, at: at, next: env.Next}, nil
}

// login trades an email and password for a token and keeps it.
func (c *apiClient) login(ctx context.Context, email, password string) error {
	raw, err := c.call(ctx, http.MethodPost, "/v1/auth/login", nil, map[string]string{"email": email, "password": password})
	if err != nil {
		return fmt.Errorf("log in: %w", err)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Token == "" {
		return errors.New("log in: the reply holds no token")
	}
	c.token = out.Token
	return nil
}

func quote(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if len(text) > maxErrorBody {
		text = text[:maxErrorBody] + "..."
	}
	return fmt.Sprintf("%q", clean(text))
}
