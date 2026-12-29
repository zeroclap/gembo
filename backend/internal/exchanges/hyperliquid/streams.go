package hyperliquid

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
)

// Positions subscribes to the account's state of the main dex, under wsfeed
// (issue #68): each session is a fresh CCXT instance, and one that fails or goes
// quiet is replaced, never reconnected. The venue states every open position in
// each message, so one that closed is a message without it. internal/pkg/positionfeed
// reads them over REST as well.
func (c *Client) Positions(ctx context.Context) (<-chan []base.ExchangePosition, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("hyperliquid: credentials required for position watching")
	}

	c.logger.Info("subscribing to position updates")
	ch := make(chan []base.ExchangePosition, 256)

	go func() {
		defer close(ch)
		if !c.markets.Wait(ctx, c.logger, c.loadMarkets) {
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
	guardPositions(api)
	api.SetMarketsFromExchange(&c.api.BaseExchange)
	return positionstream.Source{
		API:   &api.BaseExchange,
		Watch: func() ([]ccxt.Position, error) { return sharedNames(api.WatchPositions()) },
	}
}

// sharedNames gives the positions CCXT delivers Gembo's symbols in place of
// CCXT's. One whose contract cannot be named fails the session: leaving it out
// would say that it closed.
func sharedNames(positions []ccxt.Position, err error) ([]ccxt.Position, error) {
	if err != nil {
		return nil, err
	}
	for i := range positions {
		position, _ := positions[i].Info["position"].(map[string]any)
		symbol, ours := symbolOfCoin(base.InfoString(position, "coin"))
		if !ours {
			return nil, fmt.Errorf("%w: a position names no contract of the main dex", errUnreadable)
		}
		positions[i].Symbol = &symbol
	}
	return positions, nil
}

// PositionStream says what the sessions of the position stream have done.
func (c *Client) PositionStream() wsfeed.Snapshot { return c.positionStats.Snapshot() }

// Balances emits periodic account balance snapshots. The polling interval is
// managed internally — callers simply read from the returned channel.
func (c *Client) Balances(ctx context.Context) (<-chan []base.Balance, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("hyperliquid: credentials required for balance streaming")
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
	if err != nil {
		if ctx.Err() == nil {
			c.logger.Warn("fetch balance error", "error", err)
		}
		return
	}
	select {
	case ch <- balances:
	case <-ctx.Done():
	}
}

// FundingHistory emits periodic funding payment history snapshots.
// The polling interval is managed internally.
func (c *Client) FundingHistory(ctx context.Context) (<-chan []base.FundingHistoryEntry, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("hyperliquid: credentials required for funding history")
	}
	ch := make(chan []base.FundingHistoryEntry, 16)
	go func() {
		defer close(ch)
		poll(ctx, fundingHistoryPollInterval, func() { c.fetchAndEmitFundingHistory(ctx, ch) })
	}()
	return ch, nil
}

// fetchFundingHistory is one read of the funding paid and received over the last
// 48 hours.
func (c *Client) fetchFundingHistory(ctx context.Context) ([]base.FundingHistoryEntry, error) {
	payments, err := ccxtutil.WatchWithContext(ctx, func() ([]payment, error) {
		return allPages(time.Now().Add(-48*time.Hour), fundingPageMax, c.paymentsPage)
	})
	if err != nil {
		return nil, err
	}
	out := make([]base.FundingHistoryEntry, 0, len(payments))
	for _, p := range payments {
		out = append(out, base.FundingHistoryEntry{
			ID: p.key(), Symbol: p.symbol, Amount: *p.Delta.USDC, Currency: settleCoin,
			Timestamp: time.UnixMilli(p.Time).UTC(),
		})
	}
	return out, nil
}

func (c *Client) fetchAndEmitFundingHistory(ctx context.Context, ch chan<- []base.FundingHistoryEntry) {
	out, err := c.fetchFundingHistory(ctx)
	if err != nil {
		if ctx.Err() == nil {
			c.logger.Warn("fetch funding history error", "error", err)
		}
		return
	}
	if len(out) == 0 {
		return
	}
	select {
	case ch <- out:
	case <-ctx.Done():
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
