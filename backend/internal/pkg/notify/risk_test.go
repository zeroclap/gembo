package notify

import (
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func riskMessages(l RiskLeg) []domain.Notification {
	null := func(s string) decimal.NullDecimal { return decimal.NewNullDecimal(decimal.RequireFromString(s)) }
	f := RiskFigures{DistancePct: null("8"), Price: null("100"), LiquidationPrice: null("92")}
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	past := f
	past.DistancePct = null("-0.5")
	return []domain.Notification{
		LiquidationNear(l, f, 1, decimal.NewFromInt(12), decimal.NewFromInt(16), "a", at),
		LiquidationNear(l, past, 3, decimal.NewFromInt(3), decimal.NewFromInt(16), "b", at),
		LiquidationClear(l, f, decimal.NewFromInt(7), "c", at),
		RiskUnknown(l, domain.LegRiskStale, "d", at),
		RiskKnown(l, f, "e", at),
		RiskKnown(l, RiskFigures{}, "f", at),
	}
}

func TestLiquidationMessagesSayWhichLegAndWhatToDo(t *testing.T) {
	leg := RiskLeg{UserID: "u", PositionID: "pos-1", DealID: "deal-1", Symbol: "BTC/USDT:USDT", Leg: "long",
		Venue: "bybit", LongVenue: "bybit", ShortVenue: "okx"}
	messages := riskMessages(leg)
	for _, n := range messages {
		if err := Prepare(&n); err != nil {
			t.Fatalf("%s: %v", n.Topic, err)
		}
		for _, text := range []string{n.Title, n.Body} {
			// gembo prints a control character as "?", so a message is one line.
			if strings.IndexFunc(text, unicode.IsControl) >= 0 {
				t.Errorf("%s: a control character in %q", n.Topic, text)
			}
		}
		if n.UserID != "u" || n.PositionID != "pos-1" || n.DealID != "deal-1" || n.Venue != "bybit" ||
			!strings.Contains(n.Title, "BTC/USDT:USDT long leg on bybit") {
			t.Errorf("%s: %+v", n.Topic, n)
		}
	}
	for i, want := range map[int]string{
		0: "gembo positions add-margin pos-1 -leg long -to-distance 16",
		1: "at or past its liquidation price",
		3: "Do not take it for safe",
	} {
		if !strings.Contains(messages[i].Body, want) {
			t.Errorf("message %d: %q does not say %q", i, messages[i].Body, want)
		}
	}

	leg.Cross = true
	if body := riskMessages(leg)[0].Body; !strings.Contains(body, "gembo positions close pos-1") ||
		strings.Contains(body, "add-margin") {
		t.Errorf("a leg on cross margin: %q", body)
	}
}
