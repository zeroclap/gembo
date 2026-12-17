// Package storetest holds what the fakes of store.Store share, so that they
// answer a read as the Redis store does.
package storetest

import (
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
