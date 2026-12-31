// Package accountcheck is what private-smoke and the private integration tests
// ask of a venue's account reader (issue #374). It only reads.
//
// An error here can hold a venue's text, which is not for a log: Reason is what may
// be printed of it.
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
				return finding{"no wallet was read"}
			}
			var problems finding
			for _, w := range wallets {
				if w.ReadAt == nil {
					problems = append(problems, "the "+w.Name+" wallet: "+w.Problem)
				}
			}
			return problems.err()
		}},
	}
	if slices.Contains(networks.Venues, exchangeID) {
		checks = append(checks, Check{"networks", func(ctx context.Context, r base.AccountReader) error {
			list, err := r.Networks(ctx, networks.Coins)
			if err != nil {
				return err
			}
			// A name or contract that changed at the venue closes its route, so every
			// network of the table has to be found. What the venue lists instead is
			// public, and is what the table is corrected from.
			var problems finding
			for _, coin := range networks.Coins {
				var others []string
				known := map[string]bool{}
				for _, n := range list {
					if n.Coin != coin {
						continue
					}
					if _, unknown := networks.Identify(exchangeID, n); unknown == "" {
						known[n.Chain] = true
					} else {
						others = append(others, n.Chain+" ("+n.Contract+")")
					}
				}
				var missing []string
				for _, chain := range networks.ChainsOf(exchangeID)[coin] {
					if !known[chain] {
						missing = append(missing, chain)
					}
				}
				if len(missing) > 0 {
					problems = append(problems, fmt.Sprintf("%s is not found on %s; the venue also lists %s",
						coin, strings.Join(missing, ", "), strings.Join(others, ", ")))
				}
			}
			return problems.err()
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
		err = finding{"the venue did not say whose the key is"}
	}
	return info.AccountUID, err
}

// finding is what a check found wrong, in Gembo's words and what a venue makes
// public: nothing of the account.
type finding []string

func (f finding) Error() string { return strings.Join(f, "; ") }

func (f finding) err() error {
	if len(f) == 0 {
		return nil
	}
	return f
}

// Reason is why a check failed, on one line, with nothing of the account.
func Reason(err error) string {
	var f finding
	if errors.As(err, &f) {
		return strings.Join(strings.Fields(f.Error()), " ")
	}
	return base.ReadProblem(err)
}

// NotServed reports whether the venue does not give this to the key, which is an
// answer and not a failed read.
func NotServed(err error) bool {
	var un base.Unavailable
	return errors.As(err, &un)
}
