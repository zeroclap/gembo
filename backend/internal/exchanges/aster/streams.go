package aster

// The private streams: positions from the user data stream, balances and funding
// payments from REST polls.

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/positionstream"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const (
	balancePollInterval        = 15 * time.Second
	fundingHistoryPollInterval = 2 * time.Minute
	// fundingHistoryLimit is the most rows one page holds. Aster answers oldest
	// first, so a smaller page would leave out the newest payments.
	fundingHistoryLimit = int64(1000)
)

// Positions subscribes to real-time position updates via WatchPositions, under
// wsfeed (issue #68): each session is a fresh CCXT instance, and one that fails
// or goes quiet is replaced, never reconnected. An emission is what the venue's
// stream reports, which is not always every position (see positionstream), so
// the stream alone does not say what the account holds: internal/pkg/positionfeed
// reads them over REST as well.
func (c *Client) Positions(ctx context.Context) (<-chan []base.ExchangePosition, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("aster: credentials required for position watching")
	}

	c.logger.Info("subscribing to position updates")
	ch := make(chan []base.ExchangePosition, 256)

	go func() {
		defer close(ch)
		if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
			return
		}
		positionstream.Run(ctx, c.logger.With("stream", positionstream.Name), c.wsTiming, &c.positionStats, c.openPositionSession, ch)
	}()

	return ch, nil
}

// openPositionSession is a session of the position stream on a fresh CCXT
// instance. The markets must have been loaded.
func (c *Client) openPositionSession() positionstream.Source {
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)
	return positionstream.Source{
		API:   &api.BaseExchange,
		Watch: func() ([]ccxt.Position, error) { return api.WatchPositions() },
	}
}

// PositionStream says what the sessions of the position stream have done.
func (c *Client) PositionStream() wsfeed.Snapshot { return c.positionStats.Snapshot() }

// Balances emits periodic account balance snapshots. The polling interval is
// managed internally — callers simply read from the returned channel.
func (c *Client) Balances(ctx context.Context) (<-chan []base.Balance, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("aster: credentials required for balance streaming")
	}
	ch := make(chan []base.Balance, 16)
	go func() {
		defer close(ch)
		poll(ctx, balancePollInterval, func() { c.fetchAndEmitBalances(ctx, ch) })
	}()
	return ch, nil
}

func (c *Client) fetchAndEmitBalances(ctx context.Context, ch chan<- []base.Balance) {
	balances, err := ccxtutil.WatchWithContext(ctx, func() ([]base.Balance, error) { return c.FetchBalance(ctx) })
	switch {
	case isAuthOrPermissionError(err):
		c.logger.Debug("aster balance unavailable due to auth/permissions", "error", err)
	case err != nil:
		if ctx.Err() == nil {
			c.logger.Warn("fetch balance error", "error", err)
		}
	default:
		select {
		case ch <- balances:
		case <-ctx.Done():
		}
	}
}

// FundingHistory emits periodic funding payment history snapshots.
// The polling interval is managed internally.
func (c *Client) FundingHistory(ctx context.Context) (<-chan []base.FundingHistoryEntry, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("aster: credentials required for funding history")
	}
	ch := make(chan []base.FundingHistoryEntry, 16)
	go func() {
		defer close(ch)
		poll(ctx, fundingHistoryPollInterval, func() { c.fetchAndEmitFundingHistory(ctx, ch) })
	}()
	return ch, nil
}

// fetchFundingHistory is one read of the funding paid and received over the last
// 48 hours. The error is CCXT's own, unwrapped.
func (c *Client) fetchFundingHistory(ctx context.Context) ([]base.FundingHistoryEntry, error) {
	rows, err := ccxtutil.WatchWithContext(ctx, func() ([]ccxt.FundingHistory, error) {
		return c.api.FetchFundingHistory(
			ccxt.WithFetchFundingHistorySince(time.Now().Add(-48*time.Hour).UnixMilli()),
			ccxt.WithFetchFundingHistoryLimit(fundingHistoryLimit),
		)
	})
	if err != nil {
		return nil, err
	}
	return base.MapFundingHistory(rows), nil
}

func (c *Client) fetchAndEmitFundingHistory(ctx context.Context, ch chan<- []base.FundingHistoryEntry) {
	out, err := c.fetchFundingHistory(ctx)
	switch {
	case isAuthOrPermissionError(err):
		c.logger.Debug("aster funding history unavailable due to auth/permissions", "error", err)
	case err != nil:
		if ctx.Err() == nil {
			c.logger.Warn("fetch funding history error", "error", err)
		}
	case len(out) > 0:
		select {
		case ch <- out:
		case <-ctx.Done():
		}
	}
}

// poll calls read now and then every interval until ctx is cancelled.
func poll(ctx context.Context, interval time.Duration, read func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		read()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
