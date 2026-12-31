package positionmanager

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// newClientFunc builds a client for a stored credential, behind a guard. It is
// exchanges.NewPrivateExchangeFromCredential, except in tests.
type newClientFunc func(*slog.Logger, domain.ExchangeCredential, *orderguard.Guard) (base.PrivateExchange, error)

// cachedClient is a client and the key it was built from.
type cachedClient struct {
	key    domain.CredentialKey
	client base.PrivateExchange
}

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
// and kept in cache. The credential is read every time, so that a changed key is
// used from the next call and a removed one is not used again (issue #148). The
// client is built again only when the stored key is not the one it has.
func (t *Trader) legExchange(
	ctx context.Context,
	p *domain.Position,
	leg string,
	cache map[string]cachedClient,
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

	cred, err := t.userStore.GetExchangeCredentialByID(ctx, p.UserID, credentialID)
	if err != nil {
		return nil, fmt.Errorf("resolve leg credential: %w", err)
	}
	cacheKey := tradingClientKey(p.UserID, credentialID)
	if cred == nil {
		t.clientMu.Lock()
		delete(t.clients, cacheKey)
		delete(t.readers, cacheKey)
		delete(t.marginClients, cacheKey)
		delete(t.closeReaders, cacheKey)
		t.clientMu.Unlock()
		return nil, fmt.Errorf("credential %s not found for user %s", credentialID, p.UserID)
	}
	if cred.ExchangeID != exchangeID {
		return nil, fmt.Errorf("credential %s exchange %s does not match leg exchange %s", credentialID, cred.ExchangeID, exchangeID)
	}

	key := cred.Key()
	t.clientMu.RLock()
	cached, ok := cache[cacheKey]
	t.clientMu.RUnlock()
	if ok && cached.key == key {
		return cached.client, nil
	}

	logger := t.logger.With(
		slog.String("user_id", p.UserID),
		slog.String("credential_id", cred.ID),
		slog.String("exchange", cred.ExchangeID),
	)

	client, err := t.newClient(logger, *cred, guard)
	if err != nil {
		return nil, err
	}

	t.clientMu.Lock()
	defer t.clientMu.Unlock()
	if existing, ok := cache[cacheKey]; ok && existing.key == key {
		return existing.client, nil
	}
	cache[cacheKey] = cachedClient{key: key, client: client}
	return client, nil
}
