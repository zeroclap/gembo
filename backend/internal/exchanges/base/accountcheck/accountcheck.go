// Package accountcheck is what private-smoke and the private integration tests
// ask of a venue's account reader (issue #374). It only reads.
//
// An error here can hold a venue's text. It never holds an amount, an address or
// the id of an account, which are not for a log.
package accountcheck

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/networks"
)

// span is how far back movements are read: long enough to page on some venues.
const span = 14 * 24 * time.Hour

// Check is one read, by name.
type Check struct {
	Name string
	Run  func(ctx context.Context, r base.AccountReader) error
}

// Checks are the reads of an account at a venue. One the venue does not serve to
// the key fails with base.Unavailable.
func Checks(exchangeID string) []Check {
	checks := []Check{
		{"key", func(ctx context.Context, r base.AccountReader) error {
			_, err := accountUID(ctx, r)
			return err
		}},
		{"wallets", func(ctx context.Context, r base.AccountReader) error {
			wallets := r.Wallets(ctx)
			if len(wallets) == 0 {
				return errors.New("no wallet was read")
			}
			for _, w := range wallets {
				if w.ReadAt == nil {
					return fmt.Errorf("the %s wallet: %s", w.Name, w.Problem)
				}
			}
			return nil
		}},
	}
	if slices.Contains(networks.Venues, exchangeID) {
		checks = append(checks, Check{"networks", func(ctx context.Context, r base.AccountReader) error {
			list, err := r.Networks(ctx, networks.Coins)
			if err != nil {
				return err
			}
			// A name or contract that changed at the venue closes its route, so every
			// network of the table has to be found.
			for coin, chains := range networks.ChainsOf(exchangeID) {
				for _, chain := range chains {
					if !slices.ContainsFunc(list, func(n domain.CoinNetwork) bool {
						_, unknown := networks.Identify(exchangeID, n)
						return n.Coin == coin && n.Chain == chain && unknown == ""
					}) {
						return fmt.Errorf("%s on %s is not among the venue's networks as Gembo knows it", coin, chain)
					}
				}
			}
			return nil
		}}, Check{"addresses", func(ctx context.Context, r base.AccountReader) error {
			_, err := r.Addresses(ctx, base.AddressQuery{Chains: networks.ChainsOf(exchangeID)})
			return err
		}})
	}
	for _, kind := range domain.MovementKinds {
		checks = append(checks, Check{"movements_" + string(kind), func(ctx context.Context, r base.AccountReader) error {
			uid, err := accountUID(ctx, r)
			if err != nil {
				return err
			}
			now := time.Now()
			_, err = r.Movements(ctx, base.MovementQuery{Kind: kind, Since: now.Add(-span), Until: now, AccountUID: uid})
			return err
		}})
	}
	return checks
}

func accountUID(ctx context.Context, r base.AccountReader) (string, error) {
	info, err := r.InspectKey(ctx)
	if err == nil && strings.TrimSpace(info.AccountUID) == "" {
		err = errors.New("the venue did not say whose the key is")
	}
	return info.AccountUID, err
}

// NotServed reports whether the venue does not give this to the key, which is an
// answer and not a failed read.
func NotServed(err error) bool {
	var un base.Unavailable
	return errors.As(err, &un)
}
