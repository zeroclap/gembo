// Package storetest holds what the fakes of store.Store share, so that they
// answer a read as the Redis store does.
package storetest

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// SelectArbitrage answers a query over opportunities held in memory as the
// Redis store answers it over the ones it stores: the same rows, in the same
// order, with the same Next. A fake of store.Store returns it from
// ListArbitrage.
func SelectArbitrage(rows []domain.Arbitrage, q store.ArbitrageQuery) store.ArbitragePage {
	byMember := make(map[string][]domain.Arbitrage, len(rows))
	members := make([]string, 0, len(rows))
	for _, r := range rows {
		m := store.ArbitrageMember(r.Type, r.Symbol, r.ExchangeA, r.ExchangeB)
		if _, seen := byMember[m]; !seen {
			members = append(members, m)
		}
		byMember[m] = append(byMember[m], r)
	}
	picked, next := q.Pick(members)
	page := store.ArbitragePage{Rows: make([]domain.Arbitrage, 0, len(picked)), Next: next}
	for _, m := range picked {
		page.Rows = append(page.Rows, byMember[m]...)
	}
	return page
}

// ArbitrageWriter is what WriteArbitrage applies a batch through: the fake's own
// single-row methods.
type ArbitrageWriter interface {
	SetArbitrage(ctx context.Context, a domain.Arbitrage) error
	RemoveArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) error
}

// WriteArbitrage applies a batch to a fake as the Redis store does: every
// opportunity to set is stored, then every pair to remove is removed. A fake of
// store.Store returns it from WriteArbitrage, so that it need hold no second copy
// of what a row is keyed by.
func WriteArbitrage(ctx context.Context, w ArbitrageWriter, b store.ArbitrageBatch) error {
	for _, a := range b.Set {
		if err := w.SetArbitrage(ctx, a); err != nil {
			return err
		}
	}
	for _, r := range b.Remove {
		if err := w.RemoveArbitrage(ctx, r.Type, r.Symbol, r.ExchangeA, r.ExchangeB); err != nil {
			return err
		}
	}
	return nil
}
