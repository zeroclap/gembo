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
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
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
	// reloadEvery is how often the stored credentials are read again, and so how
	// long a key that was changed or removed can still be in use (issue #148).
	reloadEvery = 5 * time.Second
	// reloadWarnEvery is how often a failing read of them is logged.
	reloadWarnEvery = time.Minute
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
	// newClient builds the client for a stored credential. It is
	// exchanges.NewPrivateExchangeFromCredential, except in tests.
	newClient   func(*slog.Logger, domain.ExchangeCredential, *orderguard.Guard) (base.PrivateExchange, error)
	reloadEvery time.Duration

	wallets *wallets // nil: they are not read
	// transfers are the declared moves that are followed; nil follows none.
	transfers store.TransferStore
}

// Option configures a Collector.
type Option func(*Collector)

// New creates a Collector.
func New(
	userStore store.UserStore,
	st store.Store,
	rc *goredis.Client,
	emitter hook.Emitter,
	logger *slog.Logger,
	options ...Option,
) *Collector {
	c := &Collector{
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
		heartbeatEvery: heartbeatEvery,
		newClient:      exchanges.NewPrivateExchangeFromCredential,
		reloadEvery:    reloadEvery,
	}
	for _, o := range options {
		o(c)
	}
	return c
}

// Run collects the private data of every stored exchange credential and blocks
// until ctx is cancelled or an unrecoverable error occurs. It follows the stored
// credentials while it runs (issue #148): a new one is picked up, one whose key
// changed is started again with the new key, and a removed one is stopped. With
// none stored it waits for one.
func (c *Collector) Run(ctx context.Context) error {
	if c.userStore == nil {
		return fmt.Errorf("user store is required for credential-based private collector")
	}

	creds, err := c.userStore.ListExchangeCredentials(ctx)
	if err != nil {
		return fmt.Errorf("load private collector credentials: %w", err)
	}

	c.logger.Info("account-data collector starting",
		"credential_mode", "db_only",
		"credentials", len(creds),
	)

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return c.followCredentials(ctx, g, creds) })
	if c.wallets != nil {
		g.Go(func() error { return c.wallets.run(ctx) })
		if c.transfers != nil {
			g.Go(func() error { c.wallets.followTransfers(ctx, c.transfers); return nil })
		}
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

// collection is what runs for one credential.
type collection struct {
	key  domain.CredentialKey // what its client was built from
	stop context.CancelFunc
	done chan struct{} // closed once it has stopped
}

// followCredentials keeps a collection running in g for each stored credential,
// starting with creds, until ctx is done. While the credentials cannot be read,
// what runs goes on.
func (c *Collector) followCredentials(ctx context.Context, g *errgroup.Group, creds []domain.ExchangeCredential) error {
	running := make(map[string]collection) // by credential id
	ticker := time.NewTicker(c.reloadEvery)
	defer ticker.Stop()

	var lastWarn time.Time
	for {
		c.apply(ctx, g, running, creds)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		latest, err := c.userStore.ListExchangeCredentials(ctx)
		switch {
		case err == nil:
			creds = latest
		case ctx.Err() == nil && time.Since(lastWarn) >= reloadWarnEvery:
			lastWarn = time.Now()
			c.logger.Warn("read exchange credentials: going on with those read before", "error", err)
		}
	}
}

// apply makes what runs match creds. It stops the collection of a credential
// that is gone or has another key, and waits for it to end before it starts the
// one with the new key, so that two never publish for one account.
func (c *Collector) apply(ctx context.Context, g *errgroup.Group, running map[string]collection, creds []domain.ExchangeCredential) {
	stored := make(map[string]domain.CredentialKey, len(creds))
	for _, cred := range creds {
		stored[cred.ID] = cred.Key()
	}
	for id, r := range running {
		key, ok := stored[id]
		if ok && key == r.key {
			continue
		}
		r.stop()
		<-r.done
		delete(running, id)
		if ok {
			c.logger.Info("credential changed: starting it again", "credential_id", id)
		} else {
			c.logger.Info("credential removed: no longer collected", "credential_id", id)
		}
	}
	for _, cred := range creds {
		if _, ok := running[cred.ID]; !ok {
			running[cred.ID] = c.start(ctx, g, cred)
		}
	}
}

// start runs the collection of one credential in g. One that no client can be
// built for is kept with nothing running, so that it is reported once and not at
// every read.
func (c *Collector) start(ctx context.Context, g *errgroup.Group, cred domain.ExchangeCredential) collection {
	ctx, stop := context.WithCancel(ctx)
	r := collection{key: cred.Key(), stop: stop, done: make(chan struct{})}

	// The adapter's own logs, such as a stream session that failed or stalled
	// (issue #68), name the credential: one venue can have many.
	ex, err := c.newClient(c.logger.With("credential_id", cred.ID), cred, nil) // reads only
	if err != nil {
		c.logger.Warn("skip unsupported credential",
			"credential_id", cred.ID,
			"user_id", cred.UserID,
			"exchange", cred.ExchangeID,
			"error", err,
		)
		close(r.done)
		return r
	}

	g.Go(func() error {
		defer close(r.done)
		err := c.runExchange(ctx, credentialExchange{
			userID:       cred.UserID,
			credentialID: cred.ID,
			exchangeID:   cred.ExchangeID,
			ex:           ex,
		})
		if ctx.Err() != nil {
			return nil // it was stopped; that is no failure of the collector
		}
		return err
	})
	return r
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
