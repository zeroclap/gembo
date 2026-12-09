package store

import (
	"testing"
	"time"
)

// A token states when it was issued in whole seconds, so the cutoff is a whole
// second too, and a token issued in that second is on the ended side (issue
// #112): better a sign-in refused and made again a second later than a token
// from before the cutoff let through.
func TestIssuedThroughCutoffResolvesTheSameSecondOnTheSafeSide(t *testing.T) {
	cutoff := time.Date(2026, 12, 9, 10, 0, 30, 0, time.UTC)
	status := TokenStatus{UserCutoff: cutoff}

	for _, tc := range []struct {
		name     string
		issuedAt time.Time
		want     bool
	}{
		{"a day before", cutoff.Add(-24 * time.Hour), true},
		{"a second before", cutoff.Add(-time.Second), true},
		{"the same second, as the token states it", cutoff, true},
		{"the same second, with a fraction on the cutoff side", cutoff.Add(999 * time.Millisecond), true},
		{"the next second", cutoff.Add(time.Second), false},
		{"a day after", cutoff.Add(24 * time.Hour), false},
	} {
		if got := status.IssuedThroughCutoff(tc.issuedAt); got != tc.want {
			t.Errorf("issued %s: IssuedThroughCutoff = %v, want %v", tc.name, got, tc.want)
		}
	}

	// A cutoff stored with a fraction is the same second.
	withFraction := TokenStatus{UserCutoff: cutoff.Add(700 * time.Millisecond)}
	if !withFraction.IssuedThroughCutoff(cutoff) || withFraction.IssuedThroughCutoff(cutoff.Add(time.Second)) {
		t.Error("a cutoff with a fraction of a second did not behave as its whole second")
	}
}

// No cutoff ends nothing: a zero time must not read as "the beginning of time
// and later".
func TestNoCutoffEndsNoToken(t *testing.T) {
	var none TokenStatus
	for _, issuedAt := range []time.Time{{}, time.Unix(0, 0), time.Now(), time.Now().Add(-100 * 365 * 24 * time.Hour)} {
		if none.IssuedThroughCutoff(issuedAt) {
			t.Errorf("a status with no cutoff ended a token issued at %v", issuedAt)
		}
	}
}
