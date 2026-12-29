package pnl

import (
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

// A position long on Hyperliquid, which settles in USDC, and short on Bybit, in
// USDT: each leg is in its own coin, the totals add them one for one under both
// names, and by venue each stays in its coin (issue #339).
func TestTwoSettleCoins(t *testing.T) {
	l := newLedger()
	l.position.LongExchangeID, l.position.ShortExchangeID = "hyperliquid", "bybit"
	l.position.ShortContractSize = dec("1")
	l.order("long", "open", t0, "1@100/0.5")
	l.order("short", "open", t0, "1@100/0.25")
	l.order("long", "close", t0, "1@110/0.5")
	l.order("short", "close", t0, "1@104/0.25")
	for i := range l.fills {
		if l.fills[i].Leg == "long" {
			l.fills[i].FeeCurrency = "USDC"
		}
	}

	got := l.compute(payment("long", "-1", t0), payment("short", "2", t0))

	if !got.Complete {
		t.Fatalf("incomplete: %v", got.Issues)
	}
	if got.Currency != "USDC+USDT" || got.Long.Currency != "USDC" || got.Short.Currency != "USDT" {
		t.Errorf("currency %q, long %q, short %q", got.Currency, got.Long.Currency, got.Short.Currency)
	}
	equal(t, "long net", got.Long.Net, "8")      // 10 - 1 - 1
	equal(t, "short net", got.Short.Net, "-2.5") // -4 + 2 - 0.5
	equal(t, "net", got.Net, "5.5")              // one for one
	if len(got.Long.UnconvertedFees) != 0 {
		t.Errorf("USDC fees of a USDC leg are in the net: %v", got.Long.UnconvertedFees)
	}

	sum := Summarize([]domain.PositionPnL{got}, nil, "", "")
	if len(sum.Total) != 1 || sum.Total[0].Currency != "USDC+USDT" || !sum.Total[0].Net.Equal(dec("5.5")) {
		t.Errorf("total %+v", sum.Total)
	}
	byVenue := map[string]string{}
	for _, v := range sum.ByVenue {
		byVenue[v.Key] = v.Currency + " " + v.Net.String()
	}
	if byVenue["hyperliquid"] != "USDC 8" || byVenue["bybit"] != "USDT -2.5" {
		t.Errorf("by venue %v", byVenue)
	}

	// A fee in USDT on the USDC leg is a fee in another coin: with no price for
	// it, it is left out and named.
	l.fills[0].FeeCurrency = "USDT"
	if got := l.compute(); got.Complete || got.Long.UnconvertedFees["USDT"].IsZero() {
		t.Errorf("a USDT fee on the USDC leg: %+v %v", got.Long.UnconvertedFees, got.Issues)
	}
}
