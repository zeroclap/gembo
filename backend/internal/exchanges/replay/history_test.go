package replay

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

// withHistory is a copy of the frozen recording with two BTC settlements, one
// hour and nine hours before recordedAt.
func withHistory(t *testing.T, recordedAt time.Time) string {
	t.Helper()
	dir := copyFixtures(t)
	symbol := btc
	row := func(before time.Duration) ccxt.FundingRateHistory {
		at := recordedAt.Add(-before).UnixMilli()
		return ccxt.FundingRateHistory{Symbol: &symbol, Timestamp: &at, Info: map[string]any{"fundingRate": "0.0001"}}
	}
	writeJSON(t, dir, historyFile, map[string][]ccxt.FundingRateHistory{btc: {row(9 * time.Hour), row(time.Hour)}})
	writeJSON(t, dir, metaFile, Meta{RecordedAt: recordedAt})
	return dir
}

func TestFundingSettlementsMoveWithTheClockOnce(t *testing.T) {
	recordedAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	started := recordedAt.Add(100 * time.Hour)
	now := started
	c, err := New(discard(), "bybit", withHistory(t, recordedAt), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	read := func(since, until time.Time) []time.Time {
		got, err := c.FundingSettlements(context.Background(), btc, since, until)
		if err != nil {
			t.Fatal(err)
		}
		var at []time.Time
		for _, s := range got {
			at = append(at, s.SettledAt)
		}
		return at
	}

	want := []time.Time{started.Add(-9 * time.Hour), started.Add(-time.Hour)}
	if got := read(started.Add(-24*time.Hour), started); len(got) != 2 || !got[0].Equal(want[0]) || !got[1].Equal(want[1]) {
		t.Errorf("settlements at %v, want %v: as long before the start as before the recording", got, want)
	}
	// A settlement keeps its time as the clock moves on.
	now = started.Add(3 * time.Hour)
	if got := read(started.Add(-2*time.Hour), now); len(got) != 1 || !got[0].Equal(want[1]) {
		t.Errorf("settlements at %v, want the one at %v", got, want[1])
	}
}

// A replay that has nothing recorded must not answer that the venue paid nothing.
func TestFundingSettlementsWithNothingRecordedIsAnError(t *testing.T) {
	recordedAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	since, until := time.Now().Add(-time.Hour), time.Now()

	c, err := New(discard(), "bybit", withHistory(t, recordedAt))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.FundingSettlements(context.Background(), eth, since, until); err == nil {
		t.Error("a symbol with no recorded history was answered")
	}

	dir := withHistory(t, recordedAt)
	if err := os.Remove(filepath.Join(dir, historyFile)); err != nil {
		t.Fatal(err)
	}
	c, err = New(discard(), "binance", dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.FundingSettlements(context.Background(), btc, since, until); err == nil {
		t.Error("a recording with no history was answered")
	}
	if _, err := (allContracts{c}).AllFundingSettlements(context.Background(), since, until); err == nil {
		t.Error("a recording with no history was answered for every contract")
	}
}

func TestBrokenHistoryFixtureIsRefused(t *testing.T) {
	dir := copyFixtures(t)
	if err := os.WriteFile(filepath.Join(dir, historyFile), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFixtures(dir); err == nil {
		t.Error("a funding_history.json that does not decode was accepted")
	}
}
