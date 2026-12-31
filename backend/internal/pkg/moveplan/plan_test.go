package moveplan

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginneed"
)

const (
	tronUSDT = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	arbUSDT  = "0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9"
)

var now = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// wallet holds total of USDT, of which free can be moved.
func wallet(name, total, free string) domain.Wallet {
	at := now
	return domain.Wallet{Name: name, ReadAt: &at, Amounts: []domain.WalletAmount{
		{Coin: "USDT", Total: dec(total), Free: decimal.NewNullDecimal(dec(free))}}}
}

func account(id, exchange, uid string, kind domain.VenueAccountKind, parent string, wallets ...domain.Wallet) Account {
	return Account{
		VenueAccount: domain.VenueAccount{ID: id, ExchangeID: exchange, VenueUID: uid, Kind: kind, ParentUID: parent},
		Name:         id, Snapshot: domain.AccountSnapshot{AccountID: id, ExchangeID: exchange, Wallets: wallets},
	}
}

func chain(name, contract, fee string) domain.CoinNetwork {
	return domain.CoinNetwork{Coin: "USDT", Chain: name, Contract: contract, Deposit: true, Withdraw: true,
		WithdrawFee: decimal.NewNullDecimal(dec(fee)), WithdrawMin: decimal.NewNullDecimal(dec("10"))}
}

// world is a user's accounts at every venue, with what was read of them.
func world() Input {
	bn := account("binance", "binance", "10000001", domain.VenueAccountMaster, "",
		wallet(domain.WalletFunding, "0", "0"), wallet(domain.WalletSpot, "100", "100"), wallet(domain.WalletTrading, "900", "800"))
	bybit := account("bybit", "bybit", "20000001", domain.VenueAccountMaster, "",
		wallet(domain.WalletFunding, "50", "50"), wallet(domain.WalletTrading, "200", "150"))
	bybit.Snapshot.Addresses = []domain.DepositAddress{{Coin: "USDT", Chain: "TRX", Address: "Tbybit"}}
	sub := account("bybit-sub", "bybit", "20000002", domain.VenueAccountSub, "20000001",
		wallet(domain.WalletFunding, "0", "0"), wallet(domain.WalletTrading, "300", "300"))
	lone := account("bybit-other", "bybit", "20000009", domain.VenueAccountMaster, "", wallet(domain.WalletFunding, "0", "0"))
	unknown := account("bybit-unknown", "bybit", "20000007", domain.VenueAccountUnknown, "", wallet(domain.WalletFunding, "0", "0"))
	okx := account("okx", "okx", "30000001", domain.VenueAccountMaster, "",
		wallet(domain.WalletFunding, "500", "500"), wallet(domain.WalletTrading, "0", "0"))
	aster := account("aster", "aster", "0x1111111111111111111111111111111111112222", domain.VenueAccountWallet, "",
		wallet(domain.WalletTrading, "70", "60"))
	networks := map[string]domain.VenueNetworks{}
	for venue, names := range map[string][2]string{"binance": {"TRX", "ARBITRUM"}, "bybit": {"TRX", "ARBI"}, "okx": {"USDT-TRC20", "USDT-Arbitrum One"}} {
		networks[venue] = domain.VenueNetworks{ExchangeID: venue, ReadAt: now, Networks: []domain.CoinNetwork{
			chain(names[0], tronUSDT, "1"), chain(names[1], arbUSDT, "2")}}
	}
	return Input{Coin: "USDT", Amount: dec("500"), Accounts: []Account{bn, bybit, sub, lone, unknown, okx, aster},
		Networks: networks, Now: now}
}

func steps(p Plan) string {
	var out []string
	for _, s := range p.Steps {
		end := func(e domain.TransferEnd) string {
			id := e.AccountID
			if id == "" {
				id = "?"
			}
			if e.Wallet != "" {
				id += "." + e.Wallet
			}
			return id
		}
		line := fmt.Sprintf("%s %s>%s", s.Kind, end(s.From), end(s.To))
		if s.Network != "" {
			line += " " + s.Network
		}
		if s.Followed {
			line += " *"
		}
		out = append(out, line)
	}
	return strings.Join(out, "; ")
}

func TestPlans(t *testing.T) {
	for name, tc := range map[string]struct {
		from, to string
		change   func(*Input)
		// steps are those of a possible plan, and blocker a part of why not.
		steps, blocker, fee, warning string
	}{
		"over the cheapest network": {from: "binance", to: "bybit", fee: "1",
			steps: "wallet binance.trading>binance.spot; chain binance.spot>bybit.funding tron *; wallet bybit.funding>bybit.trading"},
		"over the named network": {from: "binance", to: "bybit", fee: "2",
			change: func(in *Input) { in.Network = "arbitrum" },
			steps:  "wallet binance.trading>binance.spot; chain binance.spot>bybit.funding arbitrum *; wallet bybit.funding>bybit.trading"},
		"a sub-account through its master": {from: "bybit-sub", to: "okx", fee: "1",
			change: func(in *Input) { in.Amount = dec("100") },
			steps: "wallet bybit-sub.trading>bybit-sub.funding; account bybit-sub.funding>bybit.funding *; " +
				"chain bybit.funding>okx.funding tron *; wallet okx.funding>okx.trading"},
		"a sub-account whose master is not connected": {from: "bybit-sub", to: "okx", fee: "1", warning: "not connected",
			change: func(in *Input) { in.Amount = dec("100"); in.Accounts = append(in.Accounts[:1], in.Accounts[2:]...) },
			steps: "wallet bybit-sub.trading>bybit-sub.funding; account bybit-sub.funding>?.funding *; " +
				"chain ?.funding>okx.funding tron *; wallet okx.funding>okx.trading"},
		"between wallets of one account": {from: "binance", to: "binance", fee: "0",
			change: func(in *Input) { in.ToWallet = domain.WalletSpot },
			steps:  "wallet binance.trading>binance.spot *"},
		"master to sub-account": {from: "bybit", to: "bybit-sub", fee: "0",
			change: func(in *Input) { in.Amount = dec("40") },
			steps:  "account bybit>bybit-sub.trading *"},
		"two accounts of one venue that are apart": {from: "bybit", to: "bybit-other", fee: "1",
			change: func(in *Input) { in.Amount = dec("100") },
			steps: "wallet bybit.trading>bybit.funding; chain bybit.funding>bybit-other.funding tron *; " +
				"wallet bybit-other.funding>bybit-other.trading"},
		"two accounts whose relation is not known": {from: "bybit", to: "bybit-unknown", blocker: "gembo accounts set"},
		"to a wallet venue": {from: "okx", to: "aster", fee: "2", warning: "checks nothing of Aster's side",
			change: func(in *Input) { in.Network, in.Amount = "arbitrum", dec("100") },
			steps:  "chain okx.funding>aster arbitrum *; bridge aster>aster arbitrum *"},
		"to a wallet venue with no network": {from: "okx", to: "aster", blocker: "name the network"},
		"to a wallet venue over Tron": {from: "okx", to: "aster", blocker: "not a network a main wallet can use",
			change: func(in *Input) { in.Network = "tron" }},
		"from a wallet venue": {from: "aster", to: "okx", warning: "not known to Gembo",
			change: func(in *Input) { in.Network, in.Amount = "arbitrum", dec("50") },
			steps:  "bridge aster>aster arbitrum *; chain aster>okx.funding arbitrum *; wallet okx.funding>okx.trading"},
		"more than is free": {from: "binance", to: "bybit", blocker: "only 900 USDT can be moved",
			change: func(in *Input) { in.Amount = dec("901") }},
		"a wallet read too long ago": {from: "binance", to: "bybit", blocker: "too old",
			change: func(in *Input) {
				old := now.Add(-time.Hour)
				in.Accounts[1].Snapshot.Wallets[0].ReadAt = &old
			}},
		"an account never read": {from: "binance", to: "bybit", blocker: "have not been read",
			change: func(in *Input) { in.Accounts[1].Snapshot.Wallets = nil }},
		"no networks read": {from: "binance", to: "bybit", blocker: "networks of Bybit have not been read",
			change: func(in *Input) { delete(in.Networks, "bybit") }},
		"a coin with no verified network": {from: "binance", to: "bybit", blocker: "no network is verified",
			change: func(in *Input) {
				in.Coin = "PEPE"
				for i := range in.Accounts {
					for j := range in.Accounts[i].Snapshot.Wallets {
						in.Accounts[i].Snapshot.Wallets[j].Amounts = []domain.WalletAmount{
							{Coin: "PEPE", Total: dec("1000"), Free: decimal.NewNullDecimal(dec("1000"))}}
					}
				}
			}},
		"below the least withdrawal": {from: "binance", to: "bybit", blocker: "below the least",
			change: func(in *Input) { in.Amount = dec("5") }},
		"an account of nobody's": {from: "nowhere", to: "bybit", blocker: "not one of yours"},
		"the same place":         {from: "bybit", to: "bybit", blocker: "two wallets"},
	} {
		in := world()
		in.FromID, in.ToID = tc.from, tc.to
		if tc.change != nil {
			tc.change(&in)
		}
		p := Make(in)
		if tc.blocker != "" {
			if p.Possible || len(p.Steps) != 0 || !strings.Contains(strings.Join(p.Blockers, "\n"), tc.blocker) {
				t.Errorf("%s: possible=%v, blockers %q, want one with %q", name, p.Possible, p.Blockers, tc.blocker)
			}
			continue
		}
		fee := ""
		if p.Fee.Valid {
			fee = p.Fee.Decimal.String()
		}
		if !p.Possible || steps(p) != tc.steps || fee != tc.fee || !strings.Contains(strings.Join(p.Warnings, "\n"), tc.warning) {
			t.Errorf("%s: possible=%v blockers=%q fee=%q warnings=%q\n steps %s\n  want %s", name, p.Possible, p.Blockers, fee, p.Warnings, steps(p), tc.steps)
		}
		for i, s := range p.Steps {
			if s.N != i+1 || s.Instruction == "" || s.Status != domain.StepPlanned {
				t.Errorf("%s: step %d = %+v", name, i, s)
			}
		}
	}
}

// The plan says what each account holds after the move against what it needs,
// and where to send.
func TestThePlanSaysWhatIsLeft(t *testing.T) {
	in := world()
	in.FromID, in.ToID = "binance", "bybit"
	in.Need = marginneed.Result{Accounts: map[marginneed.Key]marginneed.Need{
		{AccountID: "binance", Coin: "USDT"}: {Positions: dec("600")},
		{AccountID: "bybit", Coin: "USDT"}:   {Planned: dec("100")},
	}}
	in.BufferAmount = dec("50")
	in.Open = []domain.Transfer{{Coin: "USDT", Status: domain.TransferSent, Amount: dec("30"),
		From: domain.TransferEnd{AccountID: "okx"}, To: domain.TransferEnd{AccountID: "bybit"}}}
	p := Make(in)
	if !p.Possible || p.Arrives.Decimal.String() != "499" || len(p.After) != 2 {
		t.Fatalf("plan = %+v", p)
	}
	from, to := p.After[0], p.After[1]
	if from.Held.Decimal.String() != "1000" || from.After.Decimal.String() != "500" || from.Need.Decimal.String() != "650" || !from.Short {
		t.Errorf("source = %+v", from)
	}
	if to.Held.Decimal.String() != "250" || to.After.Decimal.String() != "749" || to.Need.Decimal.String() != "150" || to.Short ||
		to.InTransit.String() != "30" {
		t.Errorf("destination = %+v", to)
	}
	if s := p.Steps[1]; s.Address != "Tbybit" || p.AddressMissing || s.Contract != tronUSDT || s.Chain != "TRX" ||
		!strings.Contains(s.Instruction, "Tbybit") || !strings.Contains(s.Instruction, "499 USDT arrives") {
		t.Errorf("chain step = %+v", s)
	}
	if !strings.Contains(strings.Join(p.Warnings, "\n"), "holds 500 USDT and needs 650") {
		t.Errorf("warnings = %q", p.Warnings)
	}

	// A need that cannot be told is said, and never taken for none.
	in.Need.Elsewhere = map[string][]string{"bybit": {"a position is under a key whose account is not known"}}
	if p := Make(in); p.After[1].Need.Valid || p.After[1].Short || len(p.After[1].Notes) != 1 {
		t.Errorf("destination = %+v", p.After[1])
	}
	// No address read: the plan says where to find it.
	in = world()
	in.FromID, in.ToID, in.Amount = "bybit", "okx", dec("100")
	if p := Make(in); !p.Possible || !p.AddressMissing || !strings.Contains(p.Steps[1].Instruction, "deposit page") {
		t.Errorf("plan = %+v", p)
	}
}

// A move the operator is making is followed whatever the balances say by now,
// and what is wrong with its route is only a warning.
func TestADeclaredMoveIsFollowed(t *testing.T) {
	in := world()
	in.FromID, in.ToID, in.Declared = "binance", "bybit", true
	in.Amount = dec("5000") // more than is held: it may have left already
	old := now.Add(-time.Hour)
	in.Accounts[0].Snapshot.Wallets[1].ReadAt = &old
	for i := range in.Networks["binance"].Networks {
		in.Networks["binance"].Networks[i].Withdraw = false
	}
	p := Make(in)
	if !p.Possible || steps(p) != "chain binance.spot>bybit.funding *; wallet bybit.funding>bybit.trading" || len(p.After) != 0 {
		t.Fatalf("plan = %+v, steps %s", p.Blockers, steps(p))
	}
	if w := strings.Join(p.Warnings, "\n"); !strings.Contains(w, "too old") || !strings.Contains(w, "withdrawals are closed") {
		t.Errorf("warnings = %q", w)
	}
	// A move between wallets of one account names both.
	in.FromID, in.ToID, in.ToWallet = "binance", "binance", domain.WalletSpot
	if p := Make(in); p.Possible {
		t.Errorf("steps = %s", steps(p))
	}
	in.FromWallet = domain.WalletTrading
	if p := Make(in); !p.Possible || steps(p) != "wallet binance.trading>binance.spot *" {
		t.Errorf("plan = %q, steps %s", p.Blockers, steps(p))
	}
}
