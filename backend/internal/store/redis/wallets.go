package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// walletTTL is how long a reading of an account or of a venue's networks is
// kept. A reader judges how old one may be; this only clears what nobody writes
// any more.
const walletTTL = 24 * time.Hour

// SetAccountSnapshot stores what was last read of an account.
func (s *Store) SetAccountSnapshot(ctx context.Context, snap domain.AccountSnapshot) error {
	return s.setJSON(ctx, rediskey.AccountSnapshot(snap.AccountID), snap)
}

// SetVenueNetworks stores the networks a venue moves coins over.
func (s *Store) SetVenueNetworks(ctx context.Context, n domain.VenueNetworks) error {
	return s.setJSON(ctx, rediskey.CoinNetworks(n.ExchangeID), n)
}

// GetAccountSnapshots returns the snapshots there are, by account id.
func (s *Store) GetAccountSnapshots(ctx context.Context, accountIDs []string) (map[string]domain.AccountSnapshot, error) {
	return getJSON[domain.AccountSnapshot](ctx, s, accountIDs, rediskey.AccountSnapshot)
}

// GetVenueNetworks returns the networks there are, by exchange id.
func (s *Store) GetVenueNetworks(ctx context.Context, exchangeIDs []string) (map[string]domain.VenueNetworks, error) {
	return getJSON[domain.VenueNetworks](ctx, s, exchangeIDs, rediskey.CoinNetworks)
}

func (s *Store) setJSON(ctx context.Context, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", key, err)
	}
	if err := s.client.Set(ctx, key, data, walletTTL).Err(); err != nil {
		return fmt.Errorf("store %s: %w", key, err)
	}
	return nil
}

func getJSON[T any](ctx context.Context, s *Store, ids []string, keyOf func(string) string) (map[string]T, error) {
	out := make(map[string]T, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = keyOf(id)
	}
	values, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", keys[0], err)
	}
	for i, v := range values {
		data, ok := v.(string)
		if !ok {
			continue
		}
		var decoded T
		if err := json.Unmarshal([]byte(data), &decoded); err != nil {
			return nil, fmt.Errorf("decode %s: %w", keys[i], err)
		}
		out[ids[i]] = decoded
	}
	return out, nil
}
