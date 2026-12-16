package store

import (
	"context"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// PnLStore keeps the venue fills behind each position and the P&L computed from
// them (issue #69). Implemented by PostgreSQL.
type PnLStore interface {
	// SaveFill stores a venue trade once. A trade already stored keeps what it
	// holds, except that a fee price it lacked is added.
	SaveFill(ctx context.Context, f *domain.Fill) error
	// ListFills returns a position's fills, oldest first.
	ListFills(ctx context.Context, userID, positionID string) ([]domain.Fill, error)
	// PositionOffer returns the offer the position was opened on, which its deal
	// holds, and nil when there is no such position or it has no deal.
	PositionOffer(ctx context.Context, userID, positionID string) (*domain.Offer, error)
	// ClaimedTrades returns what of one venue and symbol already belongs to some
	// position: the venue order IDs Gembo sent, and the stored trade IDs.
	ClaimedTrades(ctx context.Context, userID, exchangeID, symbol string) (orderIDs, tradeIDs map[string]bool, err error)

	SavePositionPnL(ctx context.Context, userID string, r *domain.PositionPnL) error
	// ListPositionPnL returns the stored P&L of every position of a user.
	ListPositionPnL(ctx context.Context, userID string) ([]domain.PositionPnL, error)
	// PositionsNeedingPnL returns the positions of every user, changed since the
	// given time, that have an order a venue accepted and either no stored P&L,
	// an incomplete one, or one of an earlier status.
	PositionsNeedingPnL(ctx context.Context, since time.Time) ([]domain.PositionRef, error)
}
