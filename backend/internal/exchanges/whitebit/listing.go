package whitebit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// pathKline is the public candles of a market.
const pathKline = "/api/v1/public/kline"

// TradedOn reports whether a contract was traded in the 24 hours before at. The
// venue's market list states no listing date; the private test suites, which
// trade no contract that is new, ask this instead. A candle with no volume says
// nothing.
func (c *Client) TradedOn(ctx context.Context, symbol string, at time.Time) (bool, error) {
	market, err := c.marketID(symbol)
	if err != nil {
		return false, fmt.Errorf("whitebit candles %s: %w", symbol, err)
	}
	query := url.Values{
		"market":   {market},
		"interval": {"1h"},
		"start":    {strconv.FormatInt(at.Add(-24*time.Hour).Unix(), 10)},
		"end":      {strconv.FormatInt(at.Unix(), 10)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.private.baseURL+pathKline+"?"+query.Encode(), nil)
	if err != nil {
		return false, fmt.Errorf("whitebit candles %s: %w", symbol, err)
	}
	resp, err := c.private.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("whitebit candles %s: %w", symbol, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("whitebit candles %s: HTTP %d", symbol, resp.StatusCode)
	}

	var reply struct {
		Success bool `json:"success"`
		// Each row is the time, the open, close, high and low, and the volume in
		// the coin and in money.
		Result *[][]json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxReplyBytes)).Decode(&reply); err != nil {
		return false, fmt.Errorf("whitebit candles %s: %w: %w", symbol, errUnreadable, err)
	}
	if !reply.Success || reply.Result == nil {
		return false, fmt.Errorf("whitebit candles %s: %w", symbol, errUnreadable)
	}
	for _, row := range *reply.Result {
		var volume string
		if len(row) < 6 || json.Unmarshal(row[5], &volume) != nil {
			return false, fmt.Errorf("whitebit candles %s: %w: a candle states no volume", symbol, errUnreadable)
		}
		traded, err := strconv.ParseFloat(volume, 64)
		if err != nil {
			return false, fmt.Errorf("whitebit candles %s: %w: %w", symbol, errUnreadable, err)
		}
		if traded > 0 {
			return true, nil
		}
	}
	return false, nil
}
