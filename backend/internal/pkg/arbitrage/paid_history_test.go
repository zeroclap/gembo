package arbitrage

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// askedHistory is a PaidHistory that says the pair paid 17 % a year, and keeps
// what it was asked.
type askedHistory struct{ asked []string }

func (h *askedHistory) Paid(symbol string, long, short domain.ArbitrageLeg, _ time.Time) domain.FundingPaid {
	h.asked = append(h.asked, symbol+" long "+long.ExchangeID+" short "+short.ExchangeID)
	var p domain.FundingPaid
	p.PaidAPR7d.Decimal, p.PaidAPR7d.Valid = d("17"), true
	return p
}

// An opportunity says what was paid in the direction it has now, beside how far
// the current rate is from it; nothing else about it changes.
func TestRecomputeSaysWhatThePairPaid(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	st := newMockStore()
	for ex, rate := range map[string]string{"binance": "0.0015", "bybit": "0.0001"} {
		st.fundingRates[ex] = []domain.FundingRate{makeFundingRate(ex, sym, rate, 8)}
		st.tickers[ex] = []domain.Ticker{makeTicker(ex, sym)}
		st.markets[ex] = []domain.Market{makeMarket(ex, sym)}
	}
	one := func(t *testing.T, opts ...Option) domain.FundingArbitrage {
		t.Helper()
		if err := NewCalculator(st, slog.Default(), opts...).Recompute(context.Background(), []string{"binance", "bybit"}); err != nil {
			t.Fatal(err)
		}
		if len(st.arbitrages) != 1 {
			t.Fatalf("%d opportunities, want 1", len(st.arbitrages))
		}
		for _, a := range st.arbitrages {
			return *a.Funding
		}
		return domain.FundingArbitrage{}
	}

	without := one(t)
	if without.History != nil {
		t.Errorf("history = %+v without a source of it", without.History)
	}

	history := &askedHistory{}
	got := one(t, WithFundingHistory(history))
	if len(history.asked) != 1 || history.asked[0] != sym+" long bybit short binance" {
		t.Errorf("asked %v", history.asked)
	}
	// (0.0015 - 0.0001) a payment is 153.3 % a year.
	if got.History == nil || got.History.PaidAPR7d.Decimal.String() != "17" || got.History.CurrentVsPaid7d.Decimal.Round(4).String() != "9.0176" {
		t.Errorf("history = %+v", got.History)
	}
	if !got.APR.Equal(without.APR) || !got.Fees.NetAPRAfterFees.Equal(without.Fees.NetAPRAfterFees) {
		t.Errorf("APR %s and %s after fees, want as without history", got.APR, got.Fees.NetAPRAfterFees)
	}
}
