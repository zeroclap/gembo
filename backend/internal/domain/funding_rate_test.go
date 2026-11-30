package domain

import "testing"

func TestFundingRate_HasKnownInterval(t *testing.T) {
	tests := []struct {
		hours int
		want  bool
	}{
		{-1, false},
		{0, false},
		{1, true},
		{4, true},
		{8, true},
	}
	for _, tc := range tests {
		if got := (FundingRate{IntervalHours: tc.hours}).HasKnownInterval(); got != tc.want {
			t.Errorf("IntervalHours=%d: HasKnownInterval = %v, want %v", tc.hours, got, tc.want)
		}
	}
}
