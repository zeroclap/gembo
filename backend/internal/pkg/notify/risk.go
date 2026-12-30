package notify

import (
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// The notifications of the risk watcher (issue #360): how close a leg of a
// position is to liquidation. Each is of one user, names one leg and says why it
// was sent. internal/pkg/riskwatch decides when, and gives each its dedupe key.

// RiskLeg is the leg a message of liquidation risk is about.
type RiskLeg struct {
	UserID, PositionID, DealID, Symbol string
	// Leg is "long" or "short", and Venue the leg's exchange.
	Leg, Venue            string
	LongVenue, ShortVenue string
	// Cross is that the leg is on cross margin, which takes no margin of its own.
	Cross bool
}

// RiskFigures are what a leg was judged on. Price and LiquidationPrice are null
// when they are not known.
type RiskFigures struct {
	DistancePct, Price, LiquidationPrice decimal.NullDecimal
}

// riskData is the data of these notifications.
type riskData struct {
	Leg              string                `json:"leg"`
	Venue            string                `json:"venue"`
	Level            int                   `json:"level,omitempty"`
	LevelPct         decimal.NullDecimal   `json:"level_pct"`
	DistancePct      decimal.NullDecimal   `json:"distance_pct"`
	Price            decimal.NullDecimal   `json:"price"`
	LiquidationPrice decimal.NullDecimal   `json:"liquidation_price"`
	Unknown          domain.LegRiskUnknown `json:"unknown,omitempty"`
}

// LiquidationNear is that the leg went under a level: 1 its warn level, 2 its
// urgent level, 3 half of that. levelPct is that level's distance, and topUpPct
// the distance that the suggested top-up brings the leg to.
func LiquidationNear(l RiskLeg, f RiskFigures, level int, levelPct, topUpPct decimal.Decimal, key string,
	at time.Time) domain.Notification {
	n := riskNotification(l, domain.TopicPositionLiquidationNear, key, at)
	what := "Nearing liquidation"
	switch {
	case level >= 3:
		what, n.Severity = "Very close to liquidation", domain.SeverityCritical
	case level == 2:
		what, n.Severity = "Close to liquidation", domain.SeverityCritical
	}
	away := percent(f.DistancePct.Decimal) + " away"
	if !f.DistancePct.Decimal.IsPositive() {
		what, away = "At its liquidation price", "no distance left"
	}
	n.Title = fmt.Sprintf("%s: %s %s leg on %s, %s", what, l.Symbol, l.Leg, l.Venue, away)
	n.Body = fmt.Sprintf("The %s is %s from liquidation: the price is %s and the liquidation price %s. "+
		"You are told at %s and under. %s",
		legName(l), percent(f.DistancePct.Decimal), f.Price.Decimal, f.LiquidationPrice.Decimal, percent(levelPct),
		whatToDo(l, topUpPct))
	if !f.DistancePct.Decimal.IsPositive() {
		n.Body = fmt.Sprintf("The %s is at or past its liquidation price: the price is %s and the liquidation price %s. "+
			"Check the position now. %s",
			legName(l), f.Price.Decimal, f.LiquidationPrice.Decimal, whatToDo(l, topUpPct))
	}
	n.Data = data(riskData{Leg: l.Leg, Venue: l.Venue, Level: level, LevelPct: decimal.NewNullDecimal(levelPct),
		DistancePct: f.DistancePct, Price: f.Price, LiquidationPrice: f.LiquidationPrice})
	return n
}

// LiquidationClear is that the leg is well above its warn level again.
func LiquidationClear(l RiskLeg, f RiskFigures, warnPct decimal.Decimal, key string, at time.Time) domain.Notification {
	n := riskNotification(l, domain.TopicPositionLiquidationClear, key, at)
	n.Title = fmt.Sprintf("Clear of liquidation: %s %s leg on %s, %s away",
		l.Symbol, l.Leg, l.Venue, percent(f.DistancePct.Decimal))
	n.Body = fmt.Sprintf("The %s is %s from liquidation again, above your level of %s.",
		legName(l), percent(f.DistancePct.Decimal), percent(warnPct))
	n.Data = data(riskData{Leg: l.Leg, Venue: l.Venue, LevelPct: decimal.NewNullDecimal(warnPct),
		DistancePct: f.DistancePct, Price: f.Price, LiquidationPrice: f.LiquidationPrice})
	return n
}

// RiskUnknown is that how far the leg is from liquidation cannot be said, which
// is not that it is safe.
func RiskUnknown(l RiskLeg, reason domain.LegRiskUnknown, key string, at time.Time) domain.Notification {
	n := riskNotification(l, domain.TopicPositionRiskUnknown, key, at)
	n.Title = fmt.Sprintf("Liquidation risk unknown: %s %s leg on %s", l.Symbol, l.Leg, l.Venue)
	n.Body = fmt.Sprintf("How far the %s is from liquidation is not known: %s. Do not take it for safe. "+
		"Check the leg on %s, or with: gembo positions show %s",
		legName(l), reason.Words(), l.Venue, l.PositionID)
	n.Data = data(riskData{Leg: l.Leg, Venue: l.Venue, Unknown: reason})
	return n
}

// RiskKnown is that a leg that could not be judged can be again. The distance is
// null when the venue states no liquidation price because there is none.
func RiskKnown(l RiskLeg, f RiskFigures, key string, at time.Time) domain.Notification {
	n := riskNotification(l, domain.TopicPositionRiskKnown, key, at)
	n.Title = fmt.Sprintf("Liquidation risk judged again: %s %s leg on %s", l.Symbol, l.Leg, l.Venue)
	n.Body = fmt.Sprintf("The %s can be judged again: its venue states no liquidation price, "+
		"which is so of a long leg at 1x.", legName(l))
	if f.DistancePct.Valid {
		n.Body = fmt.Sprintf("The %s can be judged again: it is %s from liquidation.",
			legName(l), percent(f.DistancePct.Decimal))
	}
	n.Data = data(riskData{Leg: l.Leg, Venue: l.Venue, DistancePct: f.DistancePct, Price: f.Price,
		LiquidationPrice: f.LiquidationPrice})
	return n
}

// riskNotification is the part that every message of a leg has.
func riskNotification(l RiskLeg, topic domain.NotificationTopic, key string, at time.Time) domain.Notification {
	return domain.Notification{
		UserID: l.UserID, Topic: topic, DedupeKey: key, OccurredAt: at,
		PositionID: l.PositionID, DealID: l.DealID, GroupKey: l.DealID, Symbol: l.Symbol, Venue: l.Venue,
	}
}

// legName is the leg in words. Its venue is the one of its side.
func legName(l RiskLeg) string {
	return fmt.Sprintf("%s leg of %s (long %s, short %s)", l.Leg, l.Symbol, l.LongVenue, l.ShortVenue)
}

// whatToDo is how the user moves the leg away: margin, or what there is instead
// of it.
func whatToDo(l RiskLeg, topUpPct decimal.Decimal) string {
	if l.Cross {
		return fmt.Sprintf("The leg is on cross margin, so no margin can be added to it alone. Add funds to the account "+
			"on %s, or close the position: gembo positions close %s", l.Venue, l.PositionID)
	}
	return fmt.Sprintf("To add margin: gembo positions add-margin %s -leg %s -to-distance %s",
		l.PositionID, l.Leg, topUpPct)
}

// percent is d for a message: to one decimal.
func percent(d decimal.Decimal) string { return d.StringFixed(1) + "%" }
