// Package ccxtutil provides shared utilities for converting CCXT types to domain
// models. All exchange adapters delegate to these functions instead of maintaining
// their own copies.
package ccxtutil

import (
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// FloatToDecimal safely converts a *float64 to decimal.Decimal.
// Returns decimal.Zero when f is nil.
func FloatToDecimal(f *float64) decimal.Decimal {
	if f == nil {
		return decimal.Zero
	}
	return decimal.NewFromFloat(*f)
}

// DerefString safely dereferences a *string, returning "" when nil.
func DerefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// DerefBool safely dereferences a *bool, returning false when nil.
func DerefBool(b *bool) bool {
	if b == nil {
		return false
	}
	return *b
}

// MillisToTime converts a CCXT *int64 millisecond timestamp to time.Time.
// Returns the zero time for nil or non-positive values.
func MillisToTime(ts *int64) time.Time {
	if ts == nil || *ts <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(*ts).UTC()
}

// TimestampToTime converts a CCXT *float64 millisecond timestamp to time.Time.
// Returns zero time when ts is nil or zero.
func TimestampToTime(ts *float64) time.Time {
	if ts == nil || *ts == 0 {
		return time.Time{}
	}
	sec := int64(*ts) / 1000
	ns := (int64(*ts) % 1000) * int64(time.Millisecond)
	return time.Unix(sec, ns).UTC()
}

// maxIntervalHours is the longest funding interval IntervalFromString accepts.
// A longer one is treated as bad data and stays unknown.
const maxIntervalHours = 24

// IntervalFromString parses a CCXT funding interval into whole hours. CCXT
// writes it as "<n>h", except that its Gate and OKX parsers translate only a
// fixed set of intervals and pass any other through as a count of milliseconds
// (Gate's 2h arrives as "7200000").
//
// Anything else, including a part of an hour and a value outside 1 to
// maxIntervalHours, is 0 (unknown). It never substitutes a default.
func IntervalFromString(s *string) int {
	if s == nil {
		return 0
	}
	number, inHours := strings.CutSuffix(*s, "h")
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil {
		return 0
	}
	if !inHours {
		msPerHour := time.Hour.Milliseconds()
		if n%msPerHour != 0 {
			return 0
		}
		n /= msPerHour
	}
	if n < 1 || n > maxIntervalHours {
		return 0
	}
	return int(n)
}

// NormalizePositionSide converts a raw CCXT position side string to a
// domain.PositionSide. Unknown values are mapped to PositionSideNone and
// logged as a warning so new exchange quirks are visible without panicking.
func NormalizePositionSide(raw string) domain.PositionSide {
	switch strings.ToLower(raw) {
	case "long":
		return domain.PositionSideLong
	case "short":
		return domain.PositionSideShort
	case "", "none", "net", "flat":
		return domain.PositionSideNone
	default:
		slog.Warn("unknown position side from exchange, treating as none",
			"raw_side", raw)
		return domain.PositionSideNone
	}
}

// InfoAdlQuantile extracts the ADL (Auto-Deleveraging) quantile (1–5) from a
// raw CCXT position Info map. Different exchanges use different keys:
//   - Bybit: "adlRankingPercentage" (0–100)
//   - OKX:   "adlRankingPercentile" (0–100)
//
// The percentage is converted to a 1–5 quantile via ceil(pct/20).
// Returns 0 if no recognised key is present or the value cannot be parsed.
func InfoAdlQuantile(info map[string]interface{}) int {
	keys := []string{"adlRankingPercentage", "adlRankingPercentile"}
	for _, k := range keys {
		v, ok := info[k]
		if !ok {
			continue
		}
		var pct float64
		switch val := v.(type) {
		case float64:
			pct = val
		case int:
			pct = float64(val)
		default:
			continue
		}
		if pct <= 0 {
			return 0
		}
		q := int(pct / 20)
		if pct > float64(q)*20 {
			q++
		}
		if q > 5 {
			q = 5
		}
		if q < 1 {
			q = 1
		}
		return q
	}
	return 0
}

// NormalizeOrderSide converts a raw CCXT order side string to a
// domain.OrderSide. Returns the zero value and logs a warning for
// unrecognised values.
func NormalizeOrderSide(raw string) domain.OrderSide {
	switch strings.ToLower(raw) {
	case "buy":
		return domain.OrderSideBuy
	case "sell":
		return domain.OrderSideSell
	default:
		slog.Warn("unknown order side from exchange",
			"raw_side", raw)
		return ""
	}
}
