package marginneed

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

const btc = "BTC/USDT:USDT"

func request(sizeType domain.SizeType, size string, leverage int, longKey, shortKey string) json.RawMessage {
	b, err := json.Marshal(domain.DealRequest{Symbol: btc, LongExchangeID: "bybit", LongCredentialID: longKey,
		ShortExchangeID: "hyperliquid", ShortCredentialID: shortKey, SizeType: sizeType, RequestedSize: dec(size), Leverage: leverage})
	if err != nil {
		panic(err)
	}
	return b
}

func inputs() Inputs {
	accounts := map[string]string{"k1": "bybit-1", "k2": "hl-1"}
	return Inputs{
		Account: func(credential string) string { return accounts[credential] },
		Coin: func(exchange, _ string) string {
			if exchange == "hyperliquid" {
				return "USDC"
			}
			return "USDT"
		},
		Price: func(exchange, _ string) (decimal.Decimal, bool) { return dec("100"), exchange == "bybit" },
	}
}

var (
	bybit = Key{"bybit-1", "USDT"}
	hl    = Key{"hl-1", "USDC"}
)

func position(status domain.PositionStatus) domain.Position {
	return domain.Position{
		ID: "p", Status: status, Symbol: btc, SizeType: domain.SizeTypePrice, RequestedSize: dec("1000"), Leverage: 2,
		LongExchangeID: "bybit", LongCredentialID: "k1", ShortExchangeID: "hyperliquid", ShortCredentialID: "k2",
		LongFilledQty: dec("1"), ShortFilledQty: dec("1"),
	}
}

func total(t *testing.T, r Result, k Key) string {
	t.Helper()
	n := r.Accounts[k].Total()
	if !n.Valid {
		return "unknown: " + strings.Join(r.Accounts[k].Unknown, "; ")
	}
	return n.Decimal.String()
}

func TestAPositionNeedsWhatItHolds(t *testing.T) {
	p := position(domain.PositionStatusOpen)
	p.LongCollateral, p.LongInitialMargin = dec("510"), dec("500")
	p.ShortInitialMargin = dec("495")
	in := inputs()
	in.Positions = []domain.Position{p}
	r := Of(in)
	if total(t, r, bybit) != "510" || total(t, r, hl) != "495" {
		t.Errorf("bybit %s, hyperliquid %s", total(t, r, bybit), total(t, r, hl))
	}

	// A leg whose margin was not read is not one that needs none, and a leg that
	// holds nothing needs none.
	in.Positions[0].ShortInitialMargin = decimal.Zero
	in.Positions[0].LongFilledQty = decimal.Zero
	r = Of(in)
	if total(t, r, bybit) != "0" || !strings.HasPrefix(total(t, r, hl), "unknown: the position of BTC") {
		t.Errorf("bybit %s, hyperliquid %s", total(t, r, bybit), total(t, r, hl))
	}

	// What is closed needs nothing.
	in.Positions = []domain.Position{position(domain.PositionStatusClosed), position(domain.PositionStatusFailed)}
	if r := Of(in); len(r.Accounts) != 0 {
		t.Errorf("need = %+v", r.Accounts)
	}
}

// A position that is opening counts what it is meant to hold, when that is more
// than it holds.
func TestAnOpeningPosition(t *testing.T) {
	p := position(domain.PositionStatusOpening)
	p.LongCollateral = dec("100")
	p.ShortCollateral = dec("600")
	in := inputs()
	in.Positions = []domain.Position{p}
	r := Of(in)
	if total(t, r, bybit) != "500" || total(t, r, hl) != "600" {
		t.Errorf("bybit %s, hyperliquid %s", total(t, r, bybit), total(t, r, hl))
	}
}

func TestWhatIsPlanned(t *testing.T) {
	in := inputs()
	// A size in money is each leg's value; one in base units is valued at a price,
	// which hyperliquid has none of here.
	in.Armed = []domain.Deal{{Request: request(domain.SizeTypePrice, "900", 3, "k1", "k2")}}
	r := Of(in)
	if total(t, r, bybit) != "300" || total(t, r, hl) != "300" {
		t.Errorf("bybit %s, hyperliquid %s", total(t, r, bybit), total(t, r, hl))
	}
	in.Armed = []domain.Deal{{Request: request(domain.SizeTypeQuantity, "4", 2, "k1", "k2")}}
	r = Of(in)
	if total(t, r, bybit) != "200" || !strings.Contains(total(t, r, hl), "no price") {
		t.Errorf("bybit %s, hyperliquid %s", total(t, r, bybit), total(t, r, hl))
	}

	// What an entry order has still to fill is on top of what its position holds.
	p := position(domain.PositionStatusPartiallyOpen)
	p.LongCollateral, p.ShortCollateral = dec("200"), dec("200")
	in = inputs()
	in.Positions = []domain.Position{p}
	in.Orders = []domain.WorkOrder{{
		PositionID: "p", Phase: domain.WorkEntry, Entry: &domain.EntryTerms{}, Progress: domain.WorkProgress{EntryDone: dec("400")},
		Request: request(domain.SizeTypePrice, "1000", 2, "k1", "k2"),
	}}
	r = Of(in)
	if total(t, r, bybit) != "500" || r.Accounts[bybit].Planned.String() != "300" {
		t.Errorf("bybit %s %+v", total(t, r, bybit), r.Accounts[bybit])
	}
	// One that has moved on to its exit plans nothing more.
	in.Orders[0].Phase = domain.WorkExit
	if r := Of(in); total(t, r, bybit) != "200" {
		t.Errorf("bybit %s", total(t, r, bybit))
	}
}

// Margin under a key whose account is not known may be any account's of the
// venue, and is said so.
func TestAnUnknownAccount(t *testing.T) {
	in := inputs()
	in.Armed = []domain.Deal{{Request: request(domain.SizeTypePrice, "900", 3, "gone", "k2")}}
	r := Of(in)
	if len(r.Elsewhere["bybit"]) != 1 || len(r.Accounts) != 1 {
		t.Errorf("result = %+v", r)
	}
}

func TestBuffered(t *testing.T) {
	for _, tc := range []struct{ margin, amount, pct, want string }{
		{"1000", "50", "10", "1100"}, {"1000", "200", "10", "1200"}, {"0", "200", "10", "200"}, {"1000", "0", "0", "1000"},
	} {
		if got := Buffered(dec(tc.margin), dec(tc.amount), dec(tc.pct)); got.String() != tc.want {
			t.Errorf("%+v = %s", tc, got)
		}
	}
}
