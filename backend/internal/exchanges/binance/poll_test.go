package binance

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
)

// fakeFunding answers FetchFundingIntervals with intervalErrs in turn, then
// with an 8h interval.
type fakeFunding struct {
	intervalErrs  []error
	intervalCalls int
}

func (f *fakeFunding) FetchFundingRates(...ccxt.FetchFundingRatesOptions) (ccxt.FundingRates, error) {
	return ccxt.FundingRates{FundingRates: map[string]ccxt.FundingRate{
		"BTC/USDT:USDT": {Symbol: sp("BTC/USDT:USDT")},
	}}, nil
}

func (f *fakeFunding) FetchFundingIntervals(...ccxt.FetchFundingIntervalsOptions) (ccxt.FundingRates, error) {
	f.intervalCalls++
	if len(f.intervalErrs) > 0 {
		err := f.intervalErrs[0]
		f.intervalErrs = f.intervalErrs[1:]
		return ccxt.FundingRates{}, err
	}
	return ccxt.FundingRates{FundingRates: map[string]ccxt.FundingRate{
		"BTC/USDT:USDT": {Interval: sp("8h")},
	}}, nil
}

func TestPollFundingRatesIntervalErrors(t *testing.T) {
	transient := &ccxt.Error{Type: "NetworkError"}
	fatal := &ccxt.Error{Type: "BadRequest"}

	tests := []struct {
		name      string
		errs      []error
		wantCalls int
		wantHours int
	}{
		{name: "no error", wantCalls: 1, wantHours: 8},
		{name: "transient errors are retried", errs: []error{transient, transient}, wantCalls: 3, wantHours: 8},
		{name: "fatal error leaves the interval unknown", errs: []error{fatal}, wantCalls: 1, wantHours: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &fakeFunding{intervalErrs: tt.errs}
				c := &Client{funding: fake, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
				ch := make(chan domain.FundingRate, 4)

				c.pollFundingRates(context.Background(), ch)
				close(ch)

				var got []domain.FundingRate
				for fr := range ch {
					got = append(got, fr)
				}
				// One row per poll: nothing is emitted for a retried attempt.
				if len(got) != 1 || got[0].IntervalHours != tt.wantHours {
					t.Fatalf("emitted %+v, want one row with IntervalHours %d", got, tt.wantHours)
				}
				if fake.intervalCalls != tt.wantCalls {
					t.Errorf("FetchFundingIntervals calls = %d, want %d", fake.intervalCalls, tt.wantCalls)
				}
			})
		})
	}
}
