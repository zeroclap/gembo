package moves

import (
	"context"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginneed"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
)

// NeedSource is what a user has that needs margin.
type NeedSource interface {
	ListPositions(ctx context.Context, f domain.PositionFilter) ([]domain.Position, error)
	ReadDeals(ctx context.Context, userID string, f domain.DealFilter) ([]domain.DealRecord, error)
	ListWorkOrders(ctx context.Context, userID string, all bool) ([]domain.WorkOrder, error)
	ListRebalanceSettings(ctx context.Context, userID string) ([]domain.RebalanceSettings, error)
}

// ReadNeed is what each of the user's accounts needs of coin, with the user's
// buffer. It reads no price, so that the api and wallet-manager, which has none,
// answer the same: margin that can only be told with one is unknown.
func ReadNeed(ctx context.Context, src NeedSource, userID string, credentialAccounts map[string]string,
	coin string) (func(domain.VenueAccount) Need, error) {
	positions, err := src.ListPositions(ctx, domain.PositionFilter{UserID: userID, Status: []domain.PositionStatus{
		domain.PositionStatusPending, domain.PositionStatusOpening, domain.PositionStatusOpen,
		domain.PositionStatusPartiallyOpen, domain.PositionStatusClosing,
	}})
	if err != nil {
		return nil, err
	}
	records, err := src.ReadDeals(ctx, userID, domain.DealFilter{States: []domain.DealState{domain.DealStateArmed, domain.DealStateProposed}})
	if err != nil {
		return nil, err
	}
	armed := make([]domain.Deal, 0, len(records))
	for _, r := range records {
		armed = append(armed, r.Deal)
	}
	orders, err := src.ListWorkOrders(ctx, userID, false)
	if err != nil {
		return nil, err
	}
	settings, err := src.ListRebalanceSettings(ctx, userID)
	if err != nil {
		return nil, err
	}
	var bufferAmount, bufferPct decimal.Decimal
	for _, s := range settings {
		if s.Coin == coin {
			bufferAmount, bufferPct = s.BufferAmount, s.BufferPct
		}
	}
	all := marginneed.Of(marginneed.Inputs{
		Positions: positions, Armed: armed, Orders: orders,
		Account: func(credentialID string) string { return credentialAccounts[credentialID] },
		Coin:    pnl.SettleCurrency,
		Price:   func(string, string) (decimal.Decimal, bool) { return decimal.Zero, false },
	})
	return func(a domain.VenueAccount) Need { return NeedOf(all, a, coin, bufferAmount, bufferPct) }, nil
}
