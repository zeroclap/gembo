package store

import "github.com/zeroclap/gembo/internal/domain"

// ArbitrageQuery and ArbitragePage are the domain's (domain.ArbitrageQuery), so
// that a reader of market data alone, internal/pkg/marketapi, need not import
// this package with its stores of accounts, keys and orders (issue #393).
type (
	ArbitrageQuery = domain.ArbitrageQuery
	ArbitragePage  = domain.ArbitragePage
)

// ArbitrageMember names a stored pair (domain.ArbitrageMember).
func ArbitrageMember(arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) string {
	return domain.ArbitrageMember(arbType, symbol, exchangeA, exchangeB)
}
