package aster

import "time"

// Option is a functional option for configuring an Aster Client.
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

// WithAPIKey sets the address of the account's main wallet, which private calls
// are about. It is public, and a credential's api_key.
func WithAPIKey(account string) Option {
	return func(c *Client) { c.account = account }
}

// WithSecret sets the private key of the account's API wallet, which signs
// private calls. It is a credential's api_secret. See credential.go.
func WithSecret(agentKey string) Option {
	return func(c *Client) { c.agentKey = agentKey }
}
