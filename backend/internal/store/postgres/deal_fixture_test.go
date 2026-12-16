package postgres_test

import (
	"context"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// createPosition stores p with a deal of its own, as the api does.
func createPosition(ctx context.Context, ps *pgstore.Store, p *domain.Position) error {
	actor := domain.Actor{Kind: domain.ActorOperator, UserID: p.UserID}
	key := domain.OpportunityKey(p.ArbitrageType, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	d := &domain.Deal{
		OpportunityKey: key, Strategy: p.ArbitrageType, Origin: domain.DealOriginOperator, CreatedBy: actor,
		OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1, Key: key, Absent: domain.OfferGone},
	}
	return ps.CreatePositionWithDeal(ctx, d, p, domain.DealEvent{
		Kind: domain.EventCreated, At: time.Now().UTC(), Actor: actor, V: domain.DealEventVersion,
	})
}
