package rebalance

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginneed"
)

var now = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// at is an account of a venue that holds total in one wallet, of which free can
// be moved.
func at(venue, total, free string) Account {
	read := now
	return Account{ID: venue + "-1", ExchangeID: venue, Name: venue, Snapshot: domain.AccountSnapshot{Wallets: []domain.Wallet{
		{Name: domain.WalletTrading, ReadAt: &read, Amounts: []domain.WalletAmount{
			{Coin: "USDT", Total: dec(total), Free: decimal.NewNullDecimal(dec(free))}}}}}}
}

// world is $10,000 held 80/10/10 with equal targets.
func world() Input {
	third := dec("33.33")
	pct, amount := Defaults("USDT")
	return Input{
		Settings: domain.RebalanceSettings{Coin: "USDT", Targets: map[string]decimal.Decimal{"binance": third, "bybit": third, "okx": third},
			DriftPct: pct, DriftAmount: amount},
		Accounts: []Account{at("binance", "8000", "8000"), at("bybit", "1000", "1000"), at("okx", "1000", "1000")},
		Now:      now,
	}
}

func moved(r Report) string {
	var out []string
	for _, m := range r.Moves {
		out = append(out, fmt.Sprintf("%s>%s %s", m.From.ExchangeID, m.To.ExchangeID, m.Amount))
	}
	return strings.Join(out, ", ")
}

func need(in *Input, venue, margin string) {
	if in.Need.Accounts == nil {
		in.Need.Accounts = map[marginneed.Key]marginneed.Need{}
	}
	in.Need.Accounts[marginneed.Key{AccountID: venue + "-1", Coin: "USDT"}] = marginneed.Need{Positions: dec(margin)}
}

func TestEqualTargets(t *testing.T) {
	r := Of(world())
	if !r.Complete || r.Total.Decimal.String() != "10000" || moved(r) != "binance>bybit 2333.33, binance>okx 2333.33" {
		t.Fatalf("report = %+v\nmoves %s", r, moved(r))
	}
	v := r.Venues[0]
	if v.ExchangeID != "binance" || v.Target.Decimal.String() != "3333.33" || v.Gap.Decimal.String() != "4666.66" || !v.Drifted || v.Short {
		t.Errorf("binance = %+v", v)
	}
}

// A venue's need is its floor: the heavy venue keeps it, and the others share
// the rest.
func TestTheNeedIsAFloor(t *testing.T) {
	in := world()
	need(&in, "binance", "6500")
	r := Of(in)
	if moved(r) != "binance>bybit 750, binance>okx 750" {
		t.Fatalf("moves %s: %+v", moved(r), r)
	}
	if v := r.Venues[0]; v.Target.Decimal.String() != "6500" || v.Need.Decimal.String() != "6500" {
		t.Errorf("binance = %+v", v)
	}
	// The buffer is on top of the margin, and what is left over the need may
	// then be too little to have drifted.
	in.Settings.BufferPct = dec("10")
	if r := Of(in); r.Venues[0].Need.Decimal.String() != "7150" || moved(r) != "" {
		t.Errorf("with a buffer: %s %+v", moved(r), r.Venues[0])
	}
	in.Settings.DriftPct = dec("5")
	if r := Of(in); moved(r) != "binance>bybit 425, binance>okx 425" {
		t.Errorf("with a lower threshold: %s %+v", moved(r), r.Venues[0])
	}
	// What orders and positions hold is not moved, even above the need.
	in = world()
	in.Accounts[0] = at("binance", "8000", "1500")
	if r := Of(in); moved(r) != "binance>bybit 1500" {
		t.Errorf("little free: %s", moved(r))
	}
}

// When there is not enough for every need, only what is below its need is moved
// to, from whatever the others do not need.
func TestLessThanTheNeeds(t *testing.T) {
	in := world()
	need(&in, "binance", "7000")
	need(&in, "bybit", "4000")
	r := Of(in)
	if moved(r) != "binance>bybit 1000, okx>bybit 1000" || len(r.Warnings) != 1 || !r.Venues[1].Short || !r.Venues[1].Drifted {
		t.Errorf("moves %s, warnings %v, %+v", moved(r), r.Warnings, r.Venues[1])
	}
}

func TestSmallDriftIsLeftAlone(t *testing.T) {
	in := world()
	in.Accounts = []Account{at("binance", "3500", "3500"), at("bybit", "3250", "3250"), at("okx", "3250", "3250")}
	r := Of(in)
	if moved(r) != "" || r.Venues[0].Drifted {
		t.Errorf("moves %s %+v", moved(r), r.Venues[0])
	}
	// Both thresholds have to be passed.
	in.Settings.DriftPct, in.Settings.DriftAmount = dec("1"), dec("200")
	if r := Of(in); r.Venues[0].Drifted {
		t.Errorf("binance = %+v", r.Venues[0])
	}
	in.Settings.DriftAmount = dec("100")
	if r := Of(in); !r.Venues[0].Drifted || moved(r) == "" {
		t.Errorf("binance = %+v", r.Venues[0])
	}
	// A venue short of its need has drifted whatever the thresholds are.
	in.Settings.DriftPct, in.Settings.DriftAmount = dec("50"), dec("5000")
	need(&in, "bybit", "3400")
	if r := Of(in); !r.Venues[1].Short || !r.Venues[1].Drifted || moved(r) != "binance>bybit 150" {
		t.Errorf("moves %s %+v", moved(r), r.Venues[1])
	}
}

func TestASmallMoveIsMadeOnlyForANeed(t *testing.T) {
	in := world()
	in.Accounts = []Account{at("binance", "5667", "5667"), at("bybit", "3333", "3333"), at("okx", "1000", "1000")}
	// Bybit lacks 0.33, less than a tenth of the threshold of 1000.
	if r := Of(in); moved(r) != "binance>okx 2333.33" {
		t.Errorf("moves %s", moved(r))
	}
	need(&in, "bybit", "3340")
	if r := Of(in); moved(r) != "binance>okx 2330, binance>bybit 7" {
		t.Errorf("short by little: %s %+v", moved(r), r.Venues)
	}
}

func TestACoinWithNoDefaultAmount(t *testing.T) {
	if _, amount := Defaults("BTC"); !amount.IsZero() {
		t.Errorf("BTC's default amount = %s", amount)
	}
	in := world()
	in.Settings.Coin = "BTC"
	in.Settings.DriftPct, in.Settings.DriftAmount = Defaults("BTC")
	for i, held := range []string{"0.8", "0.1", "0.1"} {
		in.Accounts[i].Snapshot.Wallets[0].Amounts = []domain.WalletAmount{{Coin: "BTC", Total: dec(held), Free: decimal.NewNullDecimal(dec(held))}}
	}
	if r := Of(in); moved(r) != "binance>bybit 0.23333333, binance>okx 0.23333333" {
		t.Errorf("moves %s", moved(r))
	}
}

func TestNothingIsSuggestedFromWhatIsNotKnown(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Input)
		want   string
	}{
		"a wallet read too long ago": {func(in *Input) {
			old := now.Add(-time.Hour)
			in.Accounts[1].Snapshot.Wallets[0].ReadAt = &old
		}, "too old"},
		"an account never read": {func(in *Input) { in.Accounts[1].Snapshot.Wallets = nil }, "have not been read"},
		"free not stated": {func(in *Input) { in.Accounts[1].Snapshot.Wallets[0].Amounts[0].Free = decimal.NullDecimal{} },
			"is not stated"},
		"no account": {func(in *Input) { in.Accounts = in.Accounts[:2] }, "no account at okx"},
		"a need": {func(in *Input) {
			in.Need.Accounts = map[marginneed.Key]marginneed.Need{{AccountID: "okx-1", Coin: "USDT"}: {Unknown: []string{"no price"}}}
		}, "no price"},
		"a need under an unknown key": {func(in *Input) {
			in.Need.Elsewhere = map[string][]string{"okx": {"a position is under a key whose account is not known"}}
		}, "not known"},
	} {
		in := world()
		tc.change(&in)
		r := Of(in)
		if r.Complete || moved(r) != "" || !strings.Contains(strings.Join(r.Problems, "\n"), tc.want) || r.Venues[0].Target.Valid {
			t.Errorf("%s: complete=%v moves=%q problems=%q", name, r.Complete, moved(r), r.Problems)
		}
	}
}

func TestMoneyOnTheWay(t *testing.T) {
	in := world()
	// Sent: it has left the source's balance and counts where it goes.
	in.Accounts[0] = at("binance", "5667", "5667")
	in.Open = []domain.Transfer{{Coin: "USDT", Status: domain.TransferSent, Amount: dec("2333"),
		From: domain.TransferEnd{AccountID: "binance-1", ExchangeID: "binance"}, To: domain.TransferEnd{ExchangeID: "bybit"}}}
	r := Of(in)
	if r.Venues[1].InTransit.String() != "2333" || r.Venues[1].Held.Decimal.String() != "3333" || moved(r) != "binance>okx 2333.33" {
		t.Errorf("moves %s %+v", moved(r), r.Venues[1])
	}
	// Waiting: it is still in the source's balance, and is not suggested again.
	in = world()
	in.Open = []domain.Transfer{{Coin: "USDT", Status: domain.TransferWaiting, Amount: dec("2333"),
		From: domain.TransferEnd{AccountID: "binance-1", ExchangeID: "binance"}, To: domain.TransferEnd{ExchangeID: "bybit"}}}
	r = Of(in)
	if r.Total.Decimal.String() != "10000" || r.Venues[0].Held.Decimal.String() != "5667" || moved(r) != "binance>okx 2333.33" {
		t.Errorf("waiting: moves %s %+v", moved(r), r.Venues)
	}
	// One that ended counts nowhere.
	in.Open[0].Status = domain.TransferCancelled
	if r := Of(in); r.Venues[0].Held.Decimal.String() != "8000" {
		t.Errorf("cancelled: %+v", r.Venues[0])
	}
}

// The money comes from the account that can let the most out, and goes to the
// one that lacks its need, else one that trades.
func TestWhichAccounts(t *testing.T) {
	in := world()
	small := at("binance", "1000", "1000")
	small.ID = "binance-2"
	in.Accounts[0] = at("binance", "7000", "7000")
	in.Accounts = append(in.Accounts, small)
	trades := at("bybit", "0", "0")
	trades.ID, trades.Trades = "bybit-2", true
	in.Accounts = append(in.Accounts, trades)
	r := Of(in)
	if len(r.Moves) != 2 || r.Moves[0].From.AccountID != "binance-1" || r.Moves[0].To.AccountID != "bybit-2" {
		t.Errorf("moves = %+v", r.Moves)
	}
	need(&in, "bybit", "900")
	in.Need.Accounts[marginneed.Key{AccountID: "bybit-1", Coin: "USDT"}] = marginneed.Need{Positions: dec("1900")}
	delete(in.Need.Accounts, marginneed.Key{AccountID: "bybit-2", Coin: "USDT"})
	r = Of(in)
	for _, m := range r.Moves {
		if m.To.ExchangeID == "bybit" && m.To.AccountID != "bybit-1" {
			t.Errorf("to %s, want the account that lacks its need", m.To.AccountID)
		}
	}
}
