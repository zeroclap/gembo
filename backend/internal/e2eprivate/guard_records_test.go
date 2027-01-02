package e2eprivate

import (
	"context"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

// A halt staff start through the admin API is the kill switch the private API
// reads, and a reset leaves nothing for the next browser test (issue #396).
func TestGuardRecordsHaltPauseAndReset(t *testing.T) {
	ctx := context.Background()
	g := NewGuardRecords("operator")

	if _, _, err := g.StartHalt(ctx, domain.NewHalt{Kind: domain.HaltIncident, Message: "stopped"}, "staff"); err != nil {
		t.Fatal(err)
	}
	if err := g.PauseTrading(ctx, "operator"); err != nil {
		t.Fatal(err)
	}
	if ks, _ := g.KillSwitch(ctx); !ks.Halted {
		t.Error("a halt did not set the kill switch")
	}
	if at, _ := g.TradingPause(ctx, "operator"); at == nil {
		t.Error("a pause was not kept")
	}
	if at, _ := g.TradingPause(ctx, "second"); at != nil {
		t.Error("a pause reached another user")
	}
	if w, _ := g.WaitingOpens(ctx, "operator"); w != OperatorWaiting {
		t.Errorf("the operator's waiting opens = %+v", w)
	}
	if w, _ := g.WaitingOpens(ctx, "second"); w != (domain.WaitingOpens{}) {
		t.Errorf("another user's waiting opens = %+v", w)
	}

	if err := g.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if ks, _ := g.KillSwitch(ctx); ks.Halted {
		t.Error("a reset left the platform halted")
	}
	if at, _ := g.TradingPause(ctx, "operator"); at != nil {
		t.Error("a reset left a pause")
	}
}

// Only the operator has positions, and only those asked for are listed.
func TestGuardRecordsListTheOperatorsPositions(t *testing.T) {
	g := NewGuardRecords("operator")
	for _, tc := range []struct {
		filter domain.PositionFilter
		want   int
	}{
		{domain.PositionFilter{}, 2},
		{domain.PositionFilter{UserID: "operator", Status: []domain.PositionStatus{domain.PositionStatusOpen}}, 2},
		{domain.PositionFilter{UserID: "operator", Status: []domain.PositionStatus{domain.PositionStatusClosed}}, 0},
		{domain.PositionFilter{UserID: "second"}, 0},
	} {
		got, err := g.ListPositions(context.Background(), tc.filter)
		if err != nil || len(got) != tc.want {
			t.Errorf("%+v: %d positions (%v), want %d", tc.filter, len(got), err, tc.want)
		}
	}
}
