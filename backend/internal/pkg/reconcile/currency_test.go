package reconcile_test

import (
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/reconcile"
)

// A leg on Hyperliquid is compared with its ledger in USDC and the other leg in
// USDT; the net adds them one for one, and the comparison says so (issue #339).
func TestPositionWithTwoSettleCoins(t *testing.T) {
	in := position("p1")
	in.Position.LongExchangeID = "hyperliquid"
	for i := range in.Fills {
		if in.Fills[i].Leg == "long" {
			in.Fills[i].ExchangeID, in.Fills[i].FeeCurrency = "hyperliquid", "USDC"
		}
	}
	for i := range in.Orders {
		if in.Orders[i].Leg == "long" {
			in.Orders[i].ExchangeID = "hyperliquid"
		}
	}
	in.PnL.Currency = "USDC+USDT"
	in.PnL.Long.ExchangeID = "hyperliquid"
	rows := agreeing("p1")
	for i := range rows {
		if rows[i].CredentialID == longCred {
			rows[i].ExchangeID, rows[i].Currency = "hyperliquid", "USDC"
		}
	}
	cov := fullCoverage()
	cov[0].ExchangeID = "hyperliquid"

	got := compare(in, rows, cov)

	if got.Status != domain.ReconcileMatches {
		t.Fatalf("status %s: %v", got.Status, got.Issues)
	}
	if got.Currency != "USDC+USDT" || got.Legs[0].Currency != "USDC" || got.Legs[1].Currency != "USDT" {
		t.Errorf("currency %q, legs %q and %q", got.Currency, got.Legs[0].Currency, got.Legs[1].Currency)
	}
	if len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "1 USDC as 1 USDT") {
		t.Errorf("notes %v", got.Notes)
	}

	// The account of each leg is compared in that leg's coin.
	period := reconcile.Period(reconcile.PeriodInput{
		From: t0.Add(-time.Hour), To: now, Inputs: []reconcile.Input{in}, Entries: rows, Coverage: cov,
	}, now)
	coins := map[string]string{}
	for _, a := range period.Accounts {
		coins[a.CredentialID] = a.Currency
	}
	if coins[longCred] != "USDC" || coins[shortCred] != "USDT" {
		t.Errorf("accounts compared in %v", coins)
	}
}
