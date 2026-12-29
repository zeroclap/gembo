package whitebit

// The signed requests of the private side (issue #337, Phase 2). CCXT makes none
// of them and is given no key: CCXT 4.5.92 puts a client order ID of its own on
// an order that carries none, reads every 422 as "no such order", and has no
// ledger and no position stream for WhiteBIT.
//
// Every private call of WhiteBIT is a POST, reads included. The body names the
// path and a nonce, and is signed whole with HMAC-SHA512. The nonce is the time
// in milliseconds with nonceWindow set, so that processes that share a key do
// not have to agree on an order of their requests: the venue takes a request
// whose nonce is within 5 s of its clock and that it has not seen.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	restURLDefault = "https://whitebit.com"

	// The private endpoints the adapter calls.
	pathMarketOrder      = "/api/v4/order/collateral/market"
	pathOpenOrders       = "/api/v4/orders"
	pathOrderHistory     = "/api/v4/trade-account/order/history"
	pathExecutedHistory  = "/api/v4/trade-account/executed-history"
	pathPositions        = "/api/v4/collateral-account/positions/open"
	pathPositionsHistory = "/api/v4/collateral-account/positions/history"
	pathFundingHistory   = "/api/v4/collateral-account/funding-history"
	pathSummary          = "/api/v4/collateral-account/summary"
	pathBalanceSummary   = "/api/v4/collateral-account/balance-summary"
	pathHedgeMode        = "/api/v4/collateral-account/hedge-mode"
	pathLeverage         = "/api/v4/collateral-account/leverage"
	pathTransferHistory  = "/api/v4/main-account/transfer/history"
	pathWebsocketToken   = "/api/v4/profile/websocket_token"

	// privateTimeout bounds one request. It is generous for an order: one whose
	// reply does not come is one whose result is unknown.
	privateTimeout = 30 * time.Second
	// maxReplyBytes bounds a reply.
	maxReplyBytes = 16 << 20
)

// lastNonce is the newest nonce given in this process. The clients of one
// process share it, since several of them can hold the same key.
var lastNonce atomic.Int64

// nextNonce is the time in milliseconds, or one more than the last one given
// where two requests share a millisecond.
func nextNonce() int64 {
	for {
		last := lastNonce.Load()
		n := max(time.Now().UnixMilli(), last+1)
		if lastNonce.CompareAndSwap(last, n) {
			return n
		}
	}
}

// privateAPI signs and sends the private requests of one credential.
type privateAPI struct {
	baseURL string
	key     string
	secret  string
	// httpClient has this name and type so that the recorder of the private
	// checks can be put on it (internal/privatelive).
	httpClient *http.Client
}

func newPrivateHTTPClient() *http.Client {
	return &http.Client{
		Timeout: privateTimeout,
		// A redirected POST would be sent twice.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// apiError is a request that the venue, or something in front of it, answered
// with an HTTP status that is not a success.
type apiError struct {
	path   string
	status int
	// stated says that the body was an error of WhiteBIT's own, so that code,
	// message and fields are its words.
	stated  bool
	code    int
	message string
	// fields are the venue's "errors": what it says about each field.
	fields map[string][]string
}

func (e *apiError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "whitebit %s: HTTP %d", e.path, e.status)
	if !e.stated {
		return b.String()
	}
	fmt.Fprintf(&b, " code %d: %s", e.code, e.message)
	for _, field := range slices.Sorted(maps.Keys(e.fields)) {
		fmt.Fprintf(&b, "; %s: %s", field, strings.Join(e.fields[field], ", "))
	}
	return b.String()
}

// parseError reads the body of a failed request.
func parseError(path string, status int, body []byte) *apiError {
	e := &apiError{path: path, status: status}
	var reply struct {
		Code    *json.Number    `json:"code"`
		Message *string         `json:"message"`
		Errors  json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(body, &reply) != nil || (reply.Code == nil && reply.Message == nil) {
		return e
	}
	e.stated = true
	if reply.Code != nil {
		code, err := reply.Code.Int64()
		if err == nil {
			e.code = int(code)
		}
	}
	if reply.Message != nil {
		e.message = *reply.Message
	}
	// An error with no field to name sends an empty list where the others send an
	// object.
	var fields map[string][]string
	if json.Unmarshal(reply.Errors, &fields) == nil {
		e.fields = fields
	}
	return e
}

// refused reports whether err says that the request was not carried out: the
// venue read it and said no, it was turned away for its rate or its nonce, or it
// never left this process. Everything else, a timeout, a server error and a
// reply that does not parse, says nothing about what the venue did.
func refused(err error) bool {
	var e *apiError
	if errors.As(err, &e) {
		switch {
		case e.status == http.StatusTooManyRequests:
			return true
		case e.status == http.StatusRequestTimeout:
			return false
		}
		return e.stated && e.status >= 400 && e.status < 500
	}
	return errors.Is(err, errNotSent) || notConnected(err)
}

// notConnected reports whether a request failed before a connection existed to
// send it on.
func notConnected(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && (op.Op == "dial" || op.Op == "proxyconnect")
}

// post sends a signed request and decodes the reply into out, keeping its numbers
// as the venue wrote them.
func (a *privateAPI) post(ctx context.Context, path string, params map[string]any, out any) error {
	notMade := func(err error) error { return fmt.Errorf("whitebit %s: %w: %w", path, errNotSent, err) }
	if a.key == "" || a.secret == "" {
		return notMade(errors.New("no credential"))
	}
	body := maps.Clone(params)
	if body == nil {
		body = map[string]any{}
	}
	body["request"] = path
	body["nonce"] = nextNonce()
	body["nonceWindow"] = true
	raw, err := json.Marshal(body)
	if err != nil {
		return notMade(err)
	}
	payload := base64.StdEncoding.EncodeToString(raw)
	mac := hmac.New(sha512.New, []byte(a.secret))
	mac.Write([]byte(payload))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return notMade(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-TXC-APIKEY", a.key)
	req.Header.Set("X-TXC-PAYLOAD", payload)
	req.Header.Set("X-TXC-SIGNATURE", hex.EncodeToString(mac.Sum(nil)))

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("whitebit %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	if err != nil {
		return fmt.Errorf("whitebit %s: read reply: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseError(path, resp.StatusCode, reply)
	}
	dec := json.NewDecoder(bytes.NewReader(reply))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("whitebit %s: %w: %w", path, errUnreadable, err)
	}
	return nil
}

// errNotSent is a request that was never sent.
var errNotSent = errors.New("not sent")

// errUnreadable is a reply that is not what the endpoint answers with.
var errUnreadable = errors.New("the reply cannot be read")

// object reads an endpoint that answers with an object.
func (a *privateAPI) object(ctx context.Context, path string, params map[string]any) (map[string]any, error) {
	var reply any
	if err := a.post(ctx, path, params, &reply); err != nil {
		return nil, err
	}
	o, ok := reply.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("whitebit %s: %w: not an object", path, errUnreadable)
	}
	return o, nil
}

// list reads an endpoint that answers with a list of objects. Any other reply is
// an error, never an empty list.
func (a *privateAPI) list(ctx context.Context, path string, params map[string]any) ([]map[string]any, error) {
	var reply any
	if err := a.post(ctx, path, params, &reply); err != nil {
		return nil, err
	}
	rows, err := rowsOf(reply)
	if err != nil {
		return nil, fmt.Errorf("whitebit %s: %w", path, err)
	}
	return rows, nil
}

// rowsOf is a list of objects.
func rowsOf(v any) ([]map[string]any, error) {
	items, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: not a list", errUnreadable)
	}
	rows := make([]map[string]any, 0, len(items))
	for _, item := range items {
		row, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: not a list of objects", errUnreadable)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// byMarket is a reply that holds rows under the name of each market, which is how
// the venue answers where no market is named. An empty list is one with none.
func byMarket(v any) (map[string][]map[string]any, error) {
	if items, ok := v.([]any); ok && len(items) == 0 {
		return nil, nil
	}
	o, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: not rows by market", errUnreadable)
	}
	out := make(map[string][]map[string]any, len(o))
	for market, value := range o {
		rows, err := rowsOf(value)
		if err != nil {
			return nil, fmt.Errorf("market %s: %w", market, err)
		}
		out[market] = rows
	}
	return out, nil
}

// ofMarket is the rows of one market in a reply to a request that named it, which
// is a list of them or the object that holds them under the market's name.
func ofMarket(v any, market string) ([]map[string]any, error) {
	if _, ok := v.([]any); ok {
		return rowsOf(v)
	}
	all, err := byMarket(v)
	if err != nil {
		return nil, err
	}
	for name := range all {
		if name != market {
			return nil, fmt.Errorf("%w: rows of %s where %s was asked for", errUnreadable, name, market)
		}
	}
	return all[market], nil
}
