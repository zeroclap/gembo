package binance

import "time"

// Option is a functional option for configuring a Binance Client.
type Option func(*Client)

// WithFundingPollInterval sets the interval at which funding rates are polled.
func WithFundingPollInterval(d time.Duration) Option {
	return func(c *Client) { c.fundingPollInterval = d }
}

// WithMarketsPollInterval sets the interval at which markets are polled.
func WithMarketsPollInterval(d time.Duration) Option {
	return func(c *Client) { c.marketsPollInterval = d }
}

// WithAPIKey sets the API key for authenticated requests.
func WithAPIKey(key string) Option {
	return func(c *Client) { c.apiKey = key }
}

// WithSecret sets the API secret for authenticated requests.
func WithSecret(secret string) Option {
	return func(c *Client) { c.secret = secret }
}

// WithBookConnectionBudget sets the messages a second that a connection of the
// per-symbol book streams is planned to carry (issue #267). The contracts are
// spread over as many connections as keep each under it: Binance closes one that
// falls behind, which was measured to happen from about 3,000 a second. A value
// that is not positive keeps the default.
func WithBookConnectionBudget(messagesPerSecond int) Option {
	return func(c *Client) {
		if messagesPerSecond > 0 {
			c.bookBudget = messagesPerSecond
		}
	}
}
