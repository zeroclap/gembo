package e2epublic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zeroclap/gembo/internal/domain"
)

// ErrNotFound is returned for an API 404: the row is not (yet) served.
var ErrNotFound = errors.New("not found")

// MintToken signs a short-lived HS256 token the API will accept. The e2e runs
// the API without Postgres, so there is no login; the API accepts any token
// signed with its (ephemeral, random) AUTH_JWT_SECRET that states when it ends
// and carries an id, as every token the API issues does (issue #112).
func MintToken(secret string, ttl time.Duration, now time.Time) (string, error) {
	claims := jwt.MapClaims{
		"sub":   "e2e-public",
		"email": "e2e-public@localhost",
		"jti":   "e2e-public-" + strconv.FormatInt(now.UnixNano(), 36),
		"iat":   now.Unix(),
		"exp":   now.Add(ttl).Unix(),
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		return "", fmt.Errorf("e2e sign token: %w", err)
	}
	return signed, nil
}

// APIClient reads the REST API under test.
type APIClient struct {
	base  string
	token string
	http  *http.Client
	// pageSize is how many opportunities one request asks for; a test makes it
	// small to read in pages.
	pageSize int
}

// NewAPIClient returns a client for the API at baseURL (e.g. http://127.0.0.1:8080).
func NewAPIClient(baseURL, token string) *APIClient {
	return &APIClient{base: baseURL, token: token, http: &http.Client{Timeout: 5 * time.Second}, pageSize: opportunityPage}
}

// envelope is the API's {data, error, ts} response wrapper.
type envelope struct {
	Data json.RawMessage `json:"data"`
	// Next is where the page after this one starts, on a route that pages.
	Next  string `json:"next"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *APIClient) get(ctx context.Context, path string, out any) error {
	_, err := c.getPage(ctx, path, out)
	return err
}

// getPage is get for a route that pages: it also returns where the next page
// starts, empty after the last.
func (c *APIClient) getPage(ctx context.Context, path string, out any) (next string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return "", fmt.Errorf("e2e build request %s: %w", path, err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("e2e GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return "", fmt.Errorf("e2e read %s: %w", path, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrNotFound
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return "", fmt.Errorf("e2e GET %s: status %d, undecodable body: %w", path, resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || env.Error != nil {
		msg := ""
		if env.Error != nil {
			msg = env.Error.Code + ": " + env.Error.Message
		}
		return "", fmt.Errorf("e2e GET %s: status %d %s", path, resp.StatusCode, msg)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return "", fmt.Errorf("e2e decode %s: %w", path, err)
	}
	return env.Next, nil
}

// Health reports whether the API answers its unauthenticated health route.
func (c *APIClient) Health(ctx context.Context) error {
	var out struct {
		Status string `json:"status"`
	}
	if err := c.get(ctx, "/v1/health", &out); err != nil {
		return err
	}
	if out.Status != "ok" {
		return fmt.Errorf("e2e health: status %q", out.Status)
	}
	return nil
}

// FundingHistory returns health's row of the venue's funding history, or nil
// when it has none.
func (c *APIClient) FundingHistory(ctx context.Context, exchange string) (*HistoryStatusView, error) {
	var out struct {
		FundingHistory      []HistoryStatusView `json:"funding_history"`
		FundingHistoryError string              `json:"funding_history_error"`
	}
	if err := c.get(ctx, "/v1/health", &out); err != nil {
		return nil, err
	}
	if out.FundingHistoryError != "" {
		return nil, fmt.Errorf("e2e health: funding history %s", out.FundingHistoryError)
	}
	for _, row := range out.FundingHistory {
		if row.ExchangeID == exchange {
			return &row, nil
		}
	}
	return nil, nil
}

func symbolPath(exchange, kind, symbol string) string {
	return "/v1/exchanges/" + url.PathEscape(exchange) + "/" + kind + "/" + url.PathEscape(symbol)
}

// Market returns one market, or ErrNotFound.
func (c *APIClient) Market(ctx context.Context, exchange, symbol string) (domain.Market, error) {
	var m domain.Market
	err := c.get(ctx, symbolPath(exchange, "markets", symbol), &m)
	return m, err
}

// Ticker returns one ticker with its quality flags, or ErrNotFound.
func (c *APIClient) Ticker(ctx context.Context, exchange, symbol string) (TickerView, error) {
	var v TickerView
	err := c.get(ctx, symbolPath(exchange, "tickers", symbol), &v)
	return v, err
}

// FundingRate returns one funding rate with its freshness flags, or ErrNotFound.
func (c *APIClient) FundingRate(ctx context.Context, exchange, symbol string) (FundingView, error) {
	var v FundingView
	err := c.get(ctx, symbolPath(exchange, "funding-rates", symbol), &v)
	return v, err
}

// Markets lists every market of the exchange.
func (c *APIClient) Markets(ctx context.Context, exchange string) ([]domain.Market, error) {
	var out []domain.Market
	err := c.get(ctx, "/v1/exchanges/"+url.PathEscape(exchange)+"/markets", &out)
	return out, err
}

// Tickers lists every ticker of the exchange.
func (c *APIClient) Tickers(ctx context.Context, exchange string) ([]TickerView, error) {
	var out []TickerView
	err := c.get(ctx, "/v1/exchanges/"+url.PathEscape(exchange)+"/tickers", &out)
	return out, err
}

// FundingRates lists every funding rate of the exchange.
func (c *APIClient) FundingRates(ctx context.Context, exchange string) ([]FundingView, error) {
	var out []FundingView
	err := c.get(ctx, "/v1/exchanges/"+url.PathEscape(exchange)+"/funding-rates", &out)
	return out, err
}

// opportunityPage is how many rows one request asks for: the most the API
// gives (maxOpportunityPage), so that a list is read in few requests and none
// of them is over what a client may read.
const opportunityPage = 1000

// Opportunities lists the opportunities of one kind (domain.ArbitrageTypeFunding
// or ArbitrageTypeSpread), by pages as `gembo` reads them, so that a list of any
// size can be read. symbol, when set, limits it to that symbol's rows.
func (c *APIClient) Opportunities(ctx context.Context, kind domain.ArbitrageType, symbol string) ([]domain.Arbitrage, error) {
	var all []domain.Arbitrage
	after := ""
	for {
		q := url.Values{"limit": {strconv.Itoa(c.pageSize)}}
		if symbol != "" {
			q.Set("symbol", symbol)
		}
		if after != "" {
			q.Set("after", after)
		}
		var rows []domain.Arbitrage
		next, err := c.getPage(ctx, "/v1/arbitrage/"+url.PathEscape(string(kind))+"?"+q.Encode(), &rows)
		if err != nil {
			return all, err
		}
		all = append(all, rows...)
		if next == "" {
			return all, nil
		}
		after = next
	}
}
