// Package reconciletest runs a venue's recorded ledger through the
// reconciliation, so that each venue's adapter test can show that what it maps
// agrees with a position that traded it, and that what is not the position's is
// left out (issue #70). It is for tests only.
package reconciletest

import (
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
	"github.com/zeroclap/gembo/internal/pkg/reconcile"
)

// Credential is the account the recorded ledger belongs to.
const Credential = "cred-recorded"

// Fill is one trade of the recorded position: its ID, the venue's order ID where
// the ledger states one, and its fee.
type Fill struct {
	TradeID, OrderID string
	Close            bool
	Fee              string // positive = paid
	FeeCurrency      string
}

// Result is what the reconciliation made of a recorded ledger.
type Result struct {
	Position domain.PositionReconciliation
	// Unowned are the ledger rows that matched no position.
	Unowned []domain.LedgerEntry
}

// Run reconciles a closed position, long on the venue and short on a venue that
// was never traded, against the recorded ledger. pricePnL and funding are what
// Gembo computed for the long leg.
func Run(t *testing.T, venue, symbol string, page base.LedgerPage, fills []Fill, pricePnL, funding string) Result {
	t.Helper()
	if len(page.Entries) == 0 {
		t.Fatal("the recorded ledger is empty")
	}
	settle := pnl.SettleCurrency(venue, symbol)
	at := page.Entries[0].Timestamp
	closed := at.Add(time.Minute)

	p := &domain.Position{
		ID: "recorded", UserID: "u", Symbol: symbol, Status: domain.PositionStatusClosed, ClosedAt: &closed,
		LongExchangeID: venue, LongCredentialID: Credential,
		ShortExchangeID: "other", ShortCredentialID: "cred-other",
	}
	in := reconcile.Input{
		Position: p,
		PnL: domain.PositionPnL{
			PositionID: p.ID, Currency: settle, Complete: true,
			Long: domain.LegPnL{
				Leg: "long", ExchangeID: venue, Currency: settle,
				PricePnL: decimal.RequireFromString(pricePnL), Funding: decimal.RequireFromString(funding),
			},
		},
	}
	ordered := map[string]bool{}
	for _, f := range fills {
		action := "open"
		if f.Close {
			action = "close"
		}
		currency := f.FeeCurrency
		if currency == "" {
			currency = settle
		}
		in.Fills = append(in.Fills, domain.Fill{
			PositionID: p.ID, ExchangeID: venue, ExchangeOrderID: f.OrderID, TradeID: f.TradeID,
			Symbol: symbol, Leg: "long", Action: action,
			FeeCost: decimal.RequireFromString(f.Fee), FeeCurrency: currency, FilledAt: at,
		})
		if f.OrderID != "" && !ordered[f.OrderID] {
			ordered[f.OrderID] = true
			in.Orders = append(in.Orders, domain.ExchangeOrder{
				PositionID: p.ID, ExchangeID: venue, ExchangeOrderID: f.OrderID, Leg: "long",
				Action: action, CreatedAt: at,
			})
		}
	}
	if len(in.Orders) == 0 {
		// A venue whose ledger names no order: the order exists all the same.
		in.Orders = []domain.ExchangeOrder{{PositionID: p.ID, ExchangeID: venue, ExchangeOrderID: "order", Leg: "long", Action: "open", CreatedAt: at}}
	}

	account := domain.LedgerAccount{UserID: "u", CredentialID: Credential, ExchangeID: venue}
	entries := make([]domain.LedgerEntry, 0, len(page.Entries))
	for _, e := range page.Entries {
		entries = append(entries, e.Domain(account))
	}
	now := time.Now()
	m := reconcile.Match([]reconcile.Input{in}, entries, now)
	coverage := []domain.LedgerCoverage{{
		CredentialID: Credential, ExchangeID: venue, From: at.Add(-time.Hour), To: now.Add(time.Hour),
	}}
	return Result{
		Position: reconcile.Position(in, m.ByPosition[p.ID], coverage, m.Shared[p.ID], now),
		Unowned:  m.Unowned,
	}
}

// UnownedKeys lists the keys of the rows that matched no position, in order.
func (r Result) UnownedKeys() []string {
	keys := make([]string, 0, len(r.Unowned))
	for _, e := range r.Unowned {
		keys = append(keys, e.Key)
	}
	slices.Sort(keys)
	return keys
}
