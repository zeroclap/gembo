package kucoin

import "time"

// Option is a functional option for configuring a KuCoin Futures Client.
type Option func(*Client)

// WithFundingPollInterval sets the interval at which funding rates are polled.
func WithFundingPollInterval(d time.Duration) Option {
	return func(c *Client) { c.fundingPollInterval = d }
}

// WithMarketsPollInterval sets the interval at which markets are polled.
func WithMarketsPollInterval(d time.Duration) Option {
	return func(c *Client) { c.marketsPollInterval = d }
}

// WithPricePollInterval sets how often the last price and the 24 h figures of
// every contract are read. The best bid and ask are streamed, not polled.
func WithPricePollInterval(d time.Duration) Option {
	return func(c *Client) { c.pricePollInterval = d }
}
