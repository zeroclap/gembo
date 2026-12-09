package e2eprivate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2epublic"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// HTTPAPI is the API under test, reached over HTTP with a token that a sign-in
// gave. It is what the run uses where gembo cannot (see API), to set itself up,
// and to read the market data it selects from. It holds no database, Redis or
// venue access.
type HTTPAPI struct {
	base  string
	token string
	http  *http.Client
	// creds maps a venue to the ID of its stored credential.
	creds map[string]string
}

// NewHTTPAPI returns a client of the API at baseURL. Sign in before using it.
func NewHTTPAPI(baseURL string) *HTTPAPI {
	return &HTTPAPI{base: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 20 * time.Second}, creds: map[string]string{}}
}

// envelope is the API's {data, error, ts} wrapper.
type envelope struct {
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// do sends one request and decodes the data of the answer into out, when given.
// Any status that is not 2xx, or an error in the envelope, is an *APIError.
func (c *HTTPAPI) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("e2e encode %s %s: %w", method, path, err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return fmt.Errorf("e2e build %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("e2e %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return fmt.Errorf("e2e read %s %s: %w", method, path, err)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return &APIError{Status: resp.StatusCode, Code: "undecodable", Message: clip(string(raw))}
	}
	if resp.StatusCode/100 != 2 || env.Error != nil {
		e := &APIError{Status: resp.StatusCode}
		if env.Error != nil {
			e.Code, e.Message = env.Error.Code, env.Error.Message
		}
		return e
	}
	if out == nil || len(env.Data) == 0 || string(env.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("e2e decode %s %s: %w", method, path, err)
	}
	return nil
}

// SignIn exchanges an email and a password for a token and keeps it.
func (c *HTTPAPI) SignIn(ctx context.Context, email, password string) error {
	var out struct {
		Token string `json:"token"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/auth/login",
		map[string]string{"email": email, "password": password}, &out); err != nil {
		return fmt.Errorf("sign in: %w", err)
	}
	if out.Token == "" {
		return errors.New("sign in: the API gave no token")
	}
	c.token = out.Token
	return nil
}

// Token is the token SignIn was given, which gembo gets as GEMBO_TOKEN.
func (c *HTTPAPI) Token() string { return c.token }

// Health reports whether the API answers its health route.
func (c *HTTPAPI) Health(ctx context.Context) error {
	var out struct {
		Status string `json:"status"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/health", nil, &out); err != nil {
		return err
	}
	if out.Status != "ok" {
		return fmt.Errorf("health is %q", out.Status)
	}
	return nil
}

// AddCredential stores a venue's key through the API, as an operator does, and
// remembers its ID. The API encrypts it; this client never sees it again.
func (c *HTTPAPI) AddCredential(ctx context.Context, cred domain.ExchangeCredential) error {
	var out struct {
		ID string `json:"id"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/account/credentials", map[string]any{
		"exchange_id": cred.ExchangeID, "title": "e2e-private " + cred.ExchangeID,
		"api_key": cred.APIKey, "api_secret": cred.APISecret, "passphrase": cred.Passphrase,
		"is_default": true,
	}, &out)
	if err != nil {
		return fmt.Errorf("store the %s credential: %w", cred.ExchangeID, err)
	}
	if out.ID == "" {
		return fmt.Errorf("store the %s credential: the API gave no ID", cred.ExchangeID)
	}
	c.creds[cred.ExchangeID] = out.ID
	return nil
}

// ---- API ---------------------------------------------------------------------

// openBody is the request body of a position.
func (c *HTTPAPI) openBody(req OpenRequest) (map[string]any, error) {
	long, short := c.creds[req.Long], c.creds[req.Short]
	if long == "" || short == "" {
		return nil, fmt.Errorf("no stored credential for %s and %s", req.Long, req.Short)
	}
	body := map[string]any{
		"symbol": req.Symbol, "long_exchange_id": req.Long, "short_exchange_id": req.Short,
		"long_credential_id": long, "short_credential_id": short,
		"size_type": string(domain.SizeTypeQuantity), "requested_size": req.Quantity.String(),
		"leverage": req.Leverage,
	}
	if !req.Target.IsZero() {
		body["target_spread_pct"] = req.Target.String()
	}
	if !req.StopLoss.IsZero() {
		body["stop_loss_spread_pct"] = req.StopLoss.String()
	}
	if req.MaxHold > 0 {
		body["max_hold_duration"] = int64(req.MaxHold / time.Second)
	}
	return body, nil
}

func (c *HTTPAPI) Create(ctx context.Context, req OpenRequest) (domain.Position, error) {
	body, err := c.openBody(req)
	if err != nil {
		return domain.Position{}, err
	}
	var p domain.Position
	err = c.do(ctx, http.MethodPost, "/v1/positions", body, &p)
	return p, err
}

func (c *HTTPAPI) Position(ctx context.Context, id string) (domain.Position, error) {
	var p domain.Position
	err := c.do(ctx, http.MethodGet, "/v1/positions/"+url.PathEscape(id), nil, &p)
	return p, err
}

func (c *HTTPAPI) Active(ctx context.Context) ([]domain.Position, error) {
	var out []domain.Position
	status := strings.Join([]string{
		string(domain.PositionStatusPending), string(domain.PositionStatusOpening), string(domain.PositionStatusOpen),
		string(domain.PositionStatusPartiallyOpen), string(domain.PositionStatusClosing),
	}, ",")
	err := c.do(ctx, http.MethodGet, "/v1/positions?status="+url.QueryEscape(status), nil, &out)
	return out, err
}

func (c *HTTPAPI) Close(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/v1/positions/"+url.PathEscape(id)+"/close", nil, nil)
}

func (c *HTTPAPI) Funding(ctx context.Context, id string) ([]domain.FundingPayment, error) {
	var out []domain.FundingPayment
	err := c.do(ctx, http.MethodGet, "/v1/positions/"+url.PathEscape(id)+"/funding", nil, &out)
	return out, err
}

func (c *HTTPAPI) Halt(ctx context.Context, reason string) error {
	return c.do(ctx, http.MethodPost, "/v1/order-guard/halt", map[string]string{"reason": reason}, nil)
}

// ---- market data --------------------------------------------------------------

// PublicData reads the public market data the selection is made from: markets,
// tickers and funding rates through the API, as an operator sees them, and a
// market's order book at the venue, which the API does not serve.
type PublicData struct {
	api     *HTTPAPI
	readers map[string]base.DepthReader
}

// NewPublicData returns the market data of an API and of the public adapters
// that read order books, by venue.
func NewPublicData(api *HTTPAPI, readers map[string]base.DepthReader) *PublicData {
	return &PublicData{api: api, readers: readers}
}

// depthLevels is how many levels of a book are read: enough to cover the band
// the depth rule sums over on a liquid market.
const depthLevels = 200

// Book reads one market's order book at the venue.
func (d *PublicData) Book(ctx context.Context, venue, symbol string) (base.OrderBook, error) {
	r, ok := d.readers[venue]
	if !ok {
		return base.OrderBook{}, fmt.Errorf("no order book reader for %s", venue)
	}
	return r.FetchOrderBook(ctx, symbol, depthLevels)
}

// Snapshot reads each venue's markets, tickers and funding rates from the API.
func (d *PublicData) Snapshot(ctx context.Context, venues []string) (Snapshot, error) {
	snap := Snapshot{Now: time.Now(), Venues: map[string]map[string]*VenueView{}}
	for _, v := range venues {
		var markets []domain.Market
		var tickers []e2epublic.TickerView
		var funding []e2epublic.FundingView
		prefix := "/v1/exchanges/" + url.PathEscape(v)
		for _, read := range []struct {
			path string
			out  any
		}{{"/markets", &markets}, {"/tickers", &tickers}, {"/funding-rates", &funding}} {
			if err := d.api.do(ctx, http.MethodGet, prefix+read.path, nil, read.out); err != nil {
				return Snapshot{}, fmt.Errorf("read %s %s: %w", v, strings.TrimPrefix(read.path, "/"), err)
			}
		}
		views := map[string]*VenueView{}
		for _, m := range markets {
			views[m.Symbol] = &VenueView{Market: m}
		}
		for _, t := range tickers {
			if view := views[t.Symbol]; view != nil {
				view.Ticker = t
			}
		}
		for i := range funding {
			if view := views[funding[i].Symbol]; view != nil {
				view.Funding = &funding[i]
			}
		}
		snap.Venues[v] = views
	}
	return snap, nil
}
