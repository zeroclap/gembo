package arbitrage

import (
	"log/slog"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// An entry rule's figures are the ones the opportunity of the same pair states
// (issue #362), so that an operator can set a limit from the list.
func TestRulesReadTheFiguresAnOpportunityStates(t *testing.T) {
	calc := NewCalculator(nil, slog.Default())
	sym := "BTC/USDT:USDT"
	leg := func(venue, rate string, hours int, bid, ask string) *exchangeData {
		ticker := makeTicker(venue, sym)
		ticker.Bid, ticker.Ask = d(bid), d(ask)
		return &exchangeData{
			funding: map[string]domain.FundingRate{sym: makeFundingRate(venue, sym, rate, hours)},
			tickers: map[string]domain.Ticker{sym: ticker},
			markets: map[string]domain.Market{sym: makeMarket(venue, sym)},
		}
	}
	a := leg("binance", "0.0007", 4, "50100", "50101")
	b := leg("bybit", "0.0001", 8, "49999", "50001")
	arb := calc.computePair(sym, "binance", "bybit", a, b, time.Now().UTC())
	if arb == nil {
		t.Fatal("no opportunity")
	}
	long, short := b, a // bybit pays less, so it is the long leg

	per8h, ok := domain.Funding8hPct(long.funding[sym], short.funding[sym])
	if !ok || !domain.FundingAPRPct(per8h).Equal(arb.Funding.APR) {
		t.Errorf("funding_apr = %s, the opportunity says %s", domain.FundingAPRPct(per8h), arb.Funding.APR)
	}
	fees, ok := domain.RoundTripFeesPct(long.markets[sym], short.markets[sym])
	if net := domain.FundingAPRPct(per8h).Sub(fees); !ok || !net.Equal(arb.Funding.Fees.NetAPRAfterFees) {
		t.Errorf("net_apr = %s, the opportunity says %s", net, arb.Funding.Fees.NetAPRAfterFees)
	}
	in := domain.SpreadInOf(long.tickers[sym].Ask, short.tickers[sym].Bid)
	if !in.Valid || !in.Decimal.Equal(arb.Funding.OpenSpread) {
		t.Errorf("spread = %s, the opportunity says %s", in.Decimal, arb.Funding.OpenSpread)
	}
}
