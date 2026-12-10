// Package accountdatacollector drives the private account-data pipeline
// (positions, balances, funding history) for DB-stored user credentials.
package accountdatacollector

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/hook"
	"github.com/zeroclap/gembo/internal/pkg/positionfeed"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const (
	// heartbeatEvery is how often each credential's position feed state is
	// published. position-manager judges the state by its ages, so this only has
	// to be well inside positionfeed.HeartbeatTTL.
	heartbeatEvery = 5 * time.Second
	// heartbeatWarnEvery is how often a failing heartbeat write is logged.
	heartbeatWarnEvery = time.Minute
	// credentialsEvery is how often a collector with no credential looks for
	// the first one.
	credentialsEvery = 30 * time.Second
)

// Collector drives the private-data pipeline.
type Collector struct {
	userStore store.UserStore
	store     store.Store
	redis     *goredis.Client
	emitter   hook.Emitter
	logger    *slog.Logger

	// publish sends a position event to a Redis channel, and setHeartbeat stores
	// a credential's feed state. They are the Redis client's, except in tests.
	publish        func(ctx context.Context, channel string, payload []byte) error
	setHeartbeat   func(ctx context.Context, h positionfeed.Heartbeat) error
	feedConfig     positionfeed.Config // zero: the defaults
	heartbeatEvery time.Duration

	credentialsEvery time.Duration
}

// New creates a Collector.
func New(
	userStore store.UserStore,
	st store.Store,
	rc *goredis.Client,
	emitter hook.Emitter,
	logger *slog.Logger,
) *Collector {
	return &Collector{
		userStore: userStore,
		store:     st,
		redis:     rc,
		emitter:   emitter,
		logger:    logger,
		publish: func(ctx context.Context, channel string, payload []byte) error {
			return rc.Publish(ctx, channel, payload).Err()
		},
		setHeartbeat: func(ctx context.Context, h positionfeed.Heartbeat) error {
			return positionfeed.Publish(ctx, rc, h)
		},
		heartbeatEvery:   heartbeatEvery,
		credentialsEvery: credentialsEvery,
	}
}

// Run starts all private-data exchange pipelines and blocks until ctx is
// cancelled or an unrecoverable error occurs.
func (c *Collector) Run(ctx context.Context) error {
	if c.userStore == nil {
		return fmt.Errorf("user store is required for credential-based private collector")
	}

	clients, err := c.waitForCredentials(ctx)
	if err != nil {
		return err
	}

	c.logger.Info("account-data collector starting",
		"credential_mode", "db_only",
		"credential_clients", len(clients),
	)

	g, ctx := errgroup.WithContext(ctx)
	for _, client := range clients {
		client := client
		g.Go(func() error { return c.runExchange(ctx, client) })
	}

	err = g.Wait()
	c.logger.Info("account-data collector stopped", "error", err)
	return err
}

type credentialExchange struct {
	userID       string
	credentialID string
	exchangeID   string
	ex           base.PrivateExchange
}

// waitForCredentials returns the clients of the stored credentials, once there
// is at least one. A new installation has none until the first is saved through
// the api, and a service that exited for that would be restarted forever, which
// a deploy reports as a failure (issue #76). Credentials saved later are read
// at the next start.
func (c *Collector) waitForCredentials(ctx context.Context) ([]credentialExchange, error) {
	waiting := false
	for {
		clients, err := c.loadCredentialExchanges(ctx)
		if err != nil {
			return nil, fmt.Errorf("load private collector credentials: %w", err)
		}
		if len(clients) > 0 {
			return clients, nil
		}
		if !waiting {
			waiting = true
			c.logger.Warn("no supported exchange credentials yet: waiting for one", "check_every", c.credentialsEvery.String())
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.credentialsEvery):
		}
	}
}

func (c *Collector) loadCredentialExchanges(ctx context.Context) ([]credentialExchange, error) {
	creds, err := c.userStore.ListExchangeCredentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("list exchange credentials: %w", err)
	}

	clients := make([]credentialExchange, 0, len(creds))
	for _, cred := range creds {
		// The adapter's own logs, such as a stream session that failed or stalled
		// (issue #68), name the credential: one venue can have many.
		ex, err := exchanges.NewPrivateExchangeFromCredential(c.logger.With("credential_id", cred.ID), cred, nil) // reads only
		if err != nil {
			c.logger.Warn("skip unsupported credential",
				"credential_id", cred.ID,
				"user_id", cred.UserID,
				"exchange", cred.ExchangeID,
				"error", err,
			)
			continue
		}
		clients = append(clients, credentialExchange{
			userID:       cred.UserID,
			credentialID: cred.ID,
			exchangeID:   cred.ExchangeID,
			ex:           ex,
		})
	}

	return clients, nil
}

func (c *Collector) runExchange(ctx context.Context, client credentialExchange) error {
	c.logger.Info("starting exchange (private)",
		"exchange", client.exchangeID,
		"user_id", client.userID,
		"credential_id", client.credentialID,
	)

	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error { return client.ex.Run(ctx) })
	g.Go(func() error {
		return c.positionLoop(ctx, client.userID, client.credentialID, client.exchangeID, client.ex)
	})
	g.Go(func() error {
		return c.balanceLoop(ctx, client.userID, client.credentialID, client.exchangeID, client.ex)
	})
	g.Go(func() error {
		return c.fundingHistoryLoop(ctx, client.userID, client.credentialID, client.exchangeID, client.ex)
	})

	err := g.Wait()
	c.logger.Info("exchange stopped (private)",
		"exchange", client.exchangeID,
		"user_id", client.userID,
		"credential_id", client.credentialID,
		"error", err,
	)
	return err
}

// positionLoop keeps one credential's positions: the venue's stream, replaced
// when a session fails or stalls, and a REST read that backs it (see
// internal/pkg/positionfeed), and publishes what both find as position events and
// how recent they are as a heartbeat. position-manager acts on both, and holds
// its automatic orders when the heartbeat is old or gone (issue #68).
func (c *Collector) positionLoop(ctx context.Context, userID, credentialID, exchangeID string, ex base.PrivateExchange) error {
	logger := c.logger.With(
		"exchange", exchangeID,
		"user_id", userID,
		"credential_id", credentialID,
	)
	feed := positionfeed.New(ex, logger, c.feedConfig)

	logger.Info("position loop started")

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		err := feed.Run(ctx, func(ctx context.Context, u positionfeed.Update) {
			c.publishPositions(ctx, logger, userID, credentialID, exchangeID, u)
		})
		if err != nil && ctx.Err() == nil {
			return fmt.Errorf("start position watcher for %s: %w", exchangeID, err)
		}
		return err
	})
	g.Go(func() error {
		return c.heartbeatLoop(ctx, logger, userID, credentialID, exchangeID, feed.State)
	})

	err := g.Wait()
	if ctx.Err() != nil {
		logger.Info("position loop shutting down")
	}
	return err
}

// publishPositions publishes one event for each position of u. A position of
// zero contracts is a closed one, and the event says so.
func (c *Collector) publishPositions(ctx context.Context, logger *slog.Logger, userID, credentialID, exchangeID string, u positionfeed.Update) {
	for _, pos := range u.Positions {
		payload, err := json.Marshal(positionEvent(userID, credentialID, exchangeID, pos, u))
		if err != nil {
			logger.Error("marshal position event", "error", err)
			continue
		}
		if err := c.publish(ctx, rediskey.UserPositionStatePubSub(userID, exchangeID), payload); err != nil {
			logger.Warn("publish position event",
				"symbol", pos.Symbol,
				"source", u.Source,
				"error", err,
			)
		}
	}
}

// positionEvent is the event for one position that u read.
func positionEvent(userID, credentialID, exchangeID string, pos base.ExchangePosition, u positionfeed.Update) domain.ExchangePositionEvent {
	return domain.ExchangePositionEvent{
		UserID:            userID,
		CredentialID:      credentialID,
		ExchangeID:        exchangeID,
		Symbol:            pos.Symbol,
		Side:              pos.Side,
		Contracts:         pos.Contracts,
		EntryPrice:        pos.EntryPrice,
		MarkPrice:         pos.MarkPrice,
		LiquidationPrice:  pos.LiquidationPrice,
		UnrealizedPnL:     pos.UnrealizedPnL,
		Leverage:          pos.Leverage,
		MarginMode:        pos.MarginMode,
		Notional:          pos.Notional,
		InitialMargin:     pos.InitialMargin,
		MaintenanceMargin: pos.MaintenanceMargin,
		MarginRatio:       pos.MarginRatio,
		Collateral:        pos.Collateral,
		AdlQuantile:       pos.AdlQuantile,
		Timestamp:         u.At.UTC(),
		Source:            string(u.Source),
	}
}

// heartbeatLoop publishes the credential's feed state, now and then every
// c.heartbeatEvery, until ctx is done. A failed write is logged once a minute:
// the reader finds the heartbeat missing, which it takes for a stale feed.
func (c *Collector) heartbeatLoop(ctx context.Context, logger *slog.Logger, userID, credentialID, exchangeID string, state func() positionfeed.State) error {
	ticker := time.NewTicker(c.heartbeatEvery)
	defer ticker.Stop()

	var lastWarn time.Time
	for {
		now := time.Now()
		h := positionfeed.NewHeartbeat(userID, credentialID, exchangeID, state(), now)
		if err := c.setHeartbeat(ctx, h); err != nil && ctx.Err() == nil && now.Sub(lastWarn) >= heartbeatWarnEvery {
			lastWarn = now
			logger.Warn("publish position feed heartbeat", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (c *Collector) balanceLoop(ctx context.Context, userID, credentialID, exchangeID string, ex base.PrivateExchange) error {
	ch, err := ex.Balances(ctx)
	if err != nil {
		return fmt.Errorf("start balance stream for %s: %w", exchangeID, err)
	}

	c.logger.Info("balance loop started",
		"exchange", exchangeID,
		"user_id", userID,
		"credential_id", credentialID,
	)

	for {
		select {
		case <-ctx.Done():
			c.logger.Info("balance loop shutting down",
				"exchange", exchangeID,
				"user_id", userID,
				"credential_id", credentialID,
			)
			return ctx.Err()
		case balances, ok := <-ch:
			if !ok {
				return nil
			}
			c.storeBalances(ctx, userID, credentialID, exchangeID, balances)
		}
	}
}

func (c *Collector) storeBalances(ctx context.Context, userID, credentialID, exchangeID string, balances []base.Balance) {
	now := time.Now().UTC()
	for _, b := range balances {
		db := domain.Balance{
			UserID:       userID,
			CredentialID: credentialID,
			ExchangeID:   exchangeID,
			Currency:     b.Currency,
			Free:         b.Free,
			Used:         b.Used,
			Total:        b.Total,
			UpdatedAt:    now,
		}
		if err := c.store.SetBalance(ctx, db); err != nil {
			c.logger.Warn("store balance error",
				"exchange", exchangeID,
				"user_id", userID,
				"credential_id", credentialID,
				"currency", b.Currency,
				"error", err,
			)
		}
	}

	c.logger.Debug("balances updated",
		"exchange", exchangeID,
		"user_id", userID,
		"credential_id", credentialID,
		"count", len(balances),
	)
}

func (c *Collector) fundingHistoryLoop(ctx context.Context, userID, credentialID, exchangeID string, ex base.PrivateExchange) error {
	ch, err := ex.FundingHistory(ctx)
	if err != nil {
		return fmt.Errorf("start funding history stream for %s: %w", exchangeID, err)
	}

	c.logger.Info("funding history loop started",
		"exchange", exchangeID,
		"user_id", userID,
		"credential_id", credentialID,
	)

	for {
		select {
		case <-ctx.Done():
			c.logger.Info("funding history loop shutting down",
				"exchange", exchangeID,
				"user_id", userID,
				"credential_id", credentialID,
			)
			return ctx.Err()
		case rows, ok := <-ch:
			if !ok {
				return nil
			}
			c.publishFundingHistory(ctx, userID, credentialID, exchangeID, rows)
		}
	}
}

func (c *Collector) publishFundingHistory(ctx context.Context, userID, credentialID, exchangeID string, rows []base.FundingHistoryEntry) {
	for _, row := range rows {
		if row.Timestamp.IsZero() {
			continue
		}

		event := domain.ExchangeFundingPaymentEvent{
			UserID:       userID,
			CredentialID: credentialID,
			ExchangeID:   exchangeID,
			PaymentID:    row.ID,
			Symbol:       row.Symbol,
			Amount:       row.Amount,
			Currency:     row.Currency,
			Timestamp:    row.Timestamp,
		}
		payload, err := json.Marshal(event)
		if err != nil {
			c.logger.Error("marshal funding payment event", "error", err)
			continue
		}

		if err := c.redis.Publish(ctx, rediskey.UserFundingPaymentPubSub(userID, exchangeID), payload).Err(); err != nil {
			c.logger.Warn("publish funding payment event",
				"exchange", exchangeID,
				"user_id", userID,
				"credential_id", credentialID,
				"symbol", row.Symbol,
				"payment_id", row.ID,
				"error", err,
			)
		}
	}

	if len(rows) > 0 {
		c.logger.Debug("funding history fetched",
			"exchange", exchangeID,
			"user_id", userID,
			"credential_id", credentialID,
			"rows", len(rows),
		)
	}
}
