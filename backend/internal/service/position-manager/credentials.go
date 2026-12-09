package positionmanager

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

func tradingClientKey(userID, credentialID string) string {
	return userID + ":" + credentialID
}

func (t *Trader) tradingExchangeForLeg(ctx context.Context, p *domain.Position, leg string) (base.PrivateExchange, error) {
	return t.legExchange(ctx, p, leg, t.clients, t.guard)
}

// readingExchangeForLeg is a client of the same account that can send nothing
// and is not the one orders go through.
func (t *Trader) readingExchangeForLeg(ctx context.Context, p *domain.Position, leg string) (base.PrivateExchange, error) {
	return t.legExchange(ctx, p, leg, t.readers, nil)
}

// legExchange returns the client for one leg's credential, built behind guard
// and kept in cache.
func (t *Trader) legExchange(
	ctx context.Context,
	p *domain.Position,
	leg string,
	cache map[string]base.PrivateExchange,
	guard *orderguard.Guard,
) (base.PrivateExchange, error) {
	if t.userStore == nil {
		return nil, fmt.Errorf("user store is required for credential-based trading")
	}

	var credentialID string
	var exchangeID string
	if leg == "long" {
		credentialID = p.LongCredentialID
		exchangeID = p.LongExchangeID
	} else {
		credentialID = p.ShortCredentialID
		exchangeID = p.ShortExchangeID
	}

	// A registered client goes behind the guard like any other.
	if existing, err := t.registry.Get(exchangeID); err == nil {
		return orderguard.Wrap(existing, guard), nil
	}

	cacheKey := tradingClientKey(p.UserID, credentialID)
	t.clientMu.RLock()
	if client, ok := cache[cacheKey]; ok {
		t.clientMu.RUnlock()
		return client, nil
	}
	t.clientMu.RUnlock()

	cred, err := t.userStore.GetExchangeCredentialByID(ctx, p.UserID, credentialID)
	if err != nil {
		return nil, fmt.Errorf("resolve leg credential: %w", err)
	}
	if cred == nil {
		return nil, fmt.Errorf("credential %s not found for user %s", credentialID, p.UserID)
	}
	if cred.ExchangeID != exchangeID {
		return nil, fmt.Errorf("credential %s exchange %s does not match leg exchange %s", credentialID, cred.ExchangeID, exchangeID)
	}

	logger := t.logger.With(
		slog.String("user_id", p.UserID),
		slog.String("credential_id", cred.ID),
		slog.String("exchange", cred.ExchangeID),
	)

	client, err := exchanges.NewPrivateExchangeFromCredential(logger, *cred, guard)
	if err != nil {
		return nil, err
	}

	t.clientMu.Lock()
	defer t.clientMu.Unlock()
	if existing, ok := cache[cacheKey]; ok {
		return existing, nil
	}
	cache[cacheKey] = client
	return client, nil
}
