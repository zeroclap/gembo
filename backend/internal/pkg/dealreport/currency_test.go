package dealreport_test

import (
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

// A deal with legs in two coins has its amounts under both names, apart from the
// USDT deals: one that has a P&L by what the P&L says, one that has none by the
// venues of its legs (issue #339).
func TestMoneyOfTwoSettleCoinsIsKeptApart(t *testing.T) {
	computed := closedDeal(spec{id: "m", long: "hyperliquid", short: "bybit", apr: "10", top: "1000", net: "3", slipLong: "0.01", holdHours: 10, currency: "USDC+USDT"})
	held := held("n")
	held.Position.LongExchangeID, held.PnL = "hyperliquid", nil
	held.Deal.OfferAtCreate.Arbitrage.Funding.Long.ExchangeID = "hyperliquid"

	got := build(domain.DealsByStrategy, append(deals(), computed, held)...)

	money := map[string]domain.DealReportMoney{}
	for _, m := range got.Total.Money {
		money[m.Currency] = m
	}
	if len(money) != 2 || !money["USDT"].RealizedNet.Equal(dec("20")) || !money["USDC+USDT"].RealizedNet.Equal(dec("3")) {
		t.Errorf("money %+v", got.Total.Money)
	}
}
