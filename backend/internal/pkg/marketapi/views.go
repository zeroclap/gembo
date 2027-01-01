package marketapi

import (
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// TickerView is a ticker plus its computed quality flags.
type TickerView struct {
	domain.Ticker
	AgeMs         int64  `json:"age_ms"` // now - source_time; 0 when source_time is missing
	Stale         bool   `json:"stale"`  // source age exceeds the max; false when source_time is missing
	Valid         bool   `json:"valid"`  // structurally valid, including a present source_time
	Usable        bool   `json:"usable"` // valid and not stale: what the arbitrage worker accepts
	InvalidReason string `json:"invalid_reason,omitempty"`
}

// FundingView is a funding rate plus its computed freshness flags.
type FundingView struct {
	domain.FundingRate
	AgeMs int64 `json:"age_ms"` // now - fetched_at
	Stale bool  `json:"stale"`
}

func (h *Handlers) viewTicker(t domain.Ticker, now time.Time) TickerView {
	v := TickerView{
		Ticker: t,
		AgeMs:  t.SourceAge(now).Milliseconds(),
		Stale:  t.IsStale(now, h.quality),
		Valid:  true,
		Usable: t.Usable(now, h.quality),
	}
	if err := t.Validate(now, h.quality); err != nil {
		v.Valid = false
		v.InvalidReason = err.Error()
	}
	return v
}

func (h *Handlers) viewTickers(ts []domain.Ticker, now time.Time) []TickerView {
	out := make([]TickerView, len(ts))
	for i, t := range ts {
		out[i] = h.viewTicker(t, now)
	}
	return out
}

func (h *Handlers) viewFunding(f domain.FundingRate, now time.Time) FundingView {
	return FundingView{
		FundingRate: f,
		AgeMs:       f.FetchAge(now).Milliseconds(),
		Stale:       f.IsStale(now, h.quality),
	}
}

func (h *Handlers) viewFundings(fs []domain.FundingRate, now time.Time) []FundingView {
	out := make([]FundingView, len(fs))
	for i, f := range fs {
		out[i] = h.viewFunding(f, now)
	}
	return out
}
