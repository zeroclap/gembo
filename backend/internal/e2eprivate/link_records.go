package e2eprivate

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	LinkPositionID = "7ef6512c-d87b-4595-8e7a-508a667a4ea9"
	LinkDealID     = "a260be23-f3eb-41b1-8207-2143a2eb5a0f"
)

// LinkRecords supplies the two detail reads in the browser replay harness.
// Its handler is reachable only for GET on a position or deal ID, so there
// are no orders to simulate and the rest of each store is deliberately absent.
type LinkRecords struct {
	store.PositionStore
	store.DealStore
	userID string
}

func NewLinkRecords(userID string) LinkRecords {
	return LinkRecords{userID: userID}
}

func (s LinkRecords) GetPosition(_ context.Context, userID, id string) (*domain.Position, error) {
	if userID != s.userID || id != LinkPositionID {
		return nil, nil
	}
	return &domain.Position{
		ID: LinkPositionID, DealID: LinkDealID, Symbol: "BTC/USDT:USDT",
		Status: domain.PositionStatusClosed, SizeType: domain.SizeTypePrice,
		LongExchangeID: "bybit", ShortExchangeID: "okx",
	}, nil
}

func (s LinkRecords) ReadDeal(ctx context.Context, userID, id string) (*domain.DealRecord, error) {
	if userID != s.userID || (id != LinkDealID && id != LinkPositionID) {
		return nil, nil
	}
	p, err := s.GetPosition(ctx, userID, LinkPositionID)
	if err != nil {
		return nil, err
	}
	return &domain.DealRecord{
		Position: p,
		Deal: domain.Deal{
			ID: LinkDealID, PositionID: LinkPositionID, UserID: userID,
			OpportunityKey: "funding|BTC/USDT:USDT|bybit|okx",
			Strategy:       domain.ArbitrageTypeFunding, State: domain.DealStateClosed,
		},
	}, nil
}
