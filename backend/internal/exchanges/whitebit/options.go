package whitebit

import "time"

// Option is a functional option for configuring a WhiteBIT Client.
type Option func(*Client)

// WithFundingPollInterval sets the interval at which funding rates are polled.
func WithFundingPollInterval(d time.Duration) Option {
	return func(c *Client) { c.fundingPollInterval = d }
}

// WithMarketsPollInterval sets the interval at which markets are polled.
func WithMarketsPollInterval(d time.Duration) Option {
	return func(c *Client) { c.marketsPollInterval = d }
}

// WithTickersPollInterval sets the interval at which the price list (last price,
// 24 h volume and change) is polled over REST.
func WithTickersPollInterval(d time.Duration) Option {
	return func(c *Client) { c.tickersPollInterval = d }
}

// WithAPIKey sets the API key of the private calls.
func WithAPIKey(key string) Option {
	return func(c *Client) { c.private.key = key }
}

// WithSecret sets the secret the private calls are signed with.
func WithSecret(secret string) Option {
	return func(c *Client) { c.private.secret = secret }
}
