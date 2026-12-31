package networks

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	tronUSDT = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	ethUSDT  = "0xdAC17F958D2ee523a2206206994597C13D831ec7"
)

func TestIdentify(t *testing.T) {
	for name, tc := range map[string]struct{ venue, coin, chain, contract, want string }{
		"whole":                           {"binance", "USDT", "TRX", tronUSDT, "tron"},
		"in another case, on an EVM":      {"bybit", "USDT", "ETH", ethUSDT, "ethereum"},
		"its ending":                      {"okx", "USDT", "USDT-TRC20", "gjLj6t", "tron"},
		"an EVM's ending in another case": {"okx", "USDT", "USDT-ERC20", "831EC7", "ethereum"},
		"another contract":                {"binance", "USDT", "TRX", "TXYZ", ""},
		"too short an ending":             {"okx", "USDT", "USDT-TRC20", "Lj6t", ""},
		"another case, not an EVM":        {"binance", "USDT", "TRX", strings.ToLower(tronUSDT), ""},
		"no contract":                     {"binance", "USDT", "TRX", "", ""},
		// A fork keeps its parent's contracts, so the name has to agree too.
		"a fork":             {"binance", "USDT", "ETHW", ethUSDT, ""},
		"another coin's":     {"binance", "USDC", "ETH", ethUSDT, ""},
		"another venue's":    {"bybit", "USDT", "ARBITRUM", "0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9", ""},
		"no contract of its": {"binance", "USDC", "TRX", tronUSDT, ""},
		"legacy USDT on OP":  {"binance", "USDT", "OPTIMISM", "0x94b008aa00579c1307b0ef2c499ad98a8ce58e58", ""},
	} {
		got, why := Identify(tc.venue, domain.CoinNetwork{Coin: tc.coin, Chain: tc.chain, Contract: tc.contract})
		if got.ID != tc.want || (why == "") != (tc.want != "") {
			t.Errorf("%s: %q, %q; want %q", name, got.ID, why, tc.want)
		}
	}
}

// Two rows that shared a venue's name for a coin, or a contract, would make a
// chain two networks.
func TestTheTableNamesEachNetworkOnce(t *testing.T) {
	seen := map[string]string{}
	for _, w := range table {
		if len(w.contracts) == 0 || w.id == "" || w.name == "" {
			t.Errorf("%+v lacks something", w)
		}
		keys := []string{"id " + w.id}
		for venue, name := range w.names {
			keys = append(keys, venue+" "+name)
		}
		for coin, contract := range w.contracts {
			keys = append(keys, coin+" "+strings.ToLower(contract))
			if w.evm != strings.HasPrefix(contract, "0x") {
				t.Errorf("%s %s: %s", w.id, coin, contract)
			}
			if w.evm && w.id != "aptos" && len(contract) != 42 {
				t.Errorf("%s %s: %s has %d characters", w.id, coin, contract, len(contract))
			}
		}
		for _, k := range keys {
			if other := seen[k]; other != "" {
				t.Errorf("%q is both %s and %s", k, other, w.id)
			}
			seen[k] = w.id
		}
	}
}

func TestRoutes(t *testing.T) {
	now := time.Now()
	n := func(chain, contract, fee string, deposit, withdraw bool) domain.CoinNetwork {
		out := domain.CoinNetwork{Coin: "USDT", Chain: chain, Contract: contract, Deposit: deposit, Withdraw: withdraw,
			WithdrawMin: decimal.NewNullDecimal(decimal.NewFromInt(2)), DepositMin: decimal.NewNullDecimal(decimal.NewFromInt(5))}
		if fee != "" {
			out.WithdrawFee = decimal.NewNullDecimal(decimal.RequireFromString(fee))
		}
		return out
	}
	venues := map[string]domain.VenueNetworks{
		"binance": {ReadAt: now, Networks: []domain.CoinNetwork{
			n("TRX", tronUSDT, "1", true, true), n("ETH", ethUSDT, "0.5", true, true), n("SOL", "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB", "", true, true), n("ETHW", ethUSDT, "0", true, true)}},
		"bybit": {ReadAt: now, Networks: []domain.CoinNetwork{
			n("TRX", tronUSDT, "1", true, false), n("ETH", ethUSDT, "3", true, true), n("SOL", "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB", "0.1", true, true), n("ETHW", ethUSDT, "0", true, true)}},
		"okx": {ReadAt: now.Add(-time.Hour), Networks: []domain.CoinNetwork{n("USDT-TRC20", tronUSDT, "1", true, true)}},
	}
	show := func(routes []Route) string {
		var out []string
		for _, r := range routes {
			fee := "?"
			if r.Fee.Valid {
				fee = r.Fee.Decimal.String()
			}
			line := fmt.Sprintf("%s>%s %s fee=%s", r.From, r.To, r.Network, fee)
			if r.Chosen {
				line += " chosen"
			}
			if r.Note != "" {
				line += " (" + r.Note + ")"
			}
			if !r.Open {
				line += " closed: " + strings.Join(r.Reasons, "; ")
			}
			out = append(out, line)
		}
		return strings.Join(out, "\n")
	}
	routes := Routes("USDT", venues, now)
	want := strings.Join([]string{
		"binance>bybit ethereum fee=0.5 chosen",
		"binance>bybit tron fee=1 (costs 0.5 USDT more than Ethereum)",
		"binance>bybit solana fee=? (its fee is not known as an amount, so it cannot be compared)",
		"binance>okx tron fee=1 closed: okx was last read 1h0m0s ago",
		"bybit>binance solana fee=0.1 chosen",
		"bybit>binance ethereum fee=3 (costs 2.9 USDT more than Solana)",
		"bybit>binance tron fee=1 closed: withdrawals are closed at bybit",
		"bybit>okx tron fee=1 closed: withdrawals are closed at bybit; okx was last read 1h0m0s ago",
		"okx>binance tron fee=1 closed: okx was last read 1h0m0s ago",
		"okx>bybit tron fee=1 closed: okx was last read 1h0m0s ago",
	}, "\n")
	if got := show(routes); got != want {
		t.Errorf("routes:\n%s\nwant:\n%s", got, want)
	}
	if m := routes[0].Min; m.Decimal.String() != "5" {
		t.Errorf("least = %s, want the deposit's 5 over the withdrawal's 2", m.Decimal)
	}
	if got := Routes("USDT", nil, now); len(got) != 0 {
		t.Errorf("routes with nothing read: %+v", got)
	}
	// A rate on top of the fee makes it no amount.
	rate := venues["binance"].Networks[1]
	rate.WithdrawFeeRate = decimal.NewNullDecimal(decimal.RequireFromString("0.001"))
	venues["binance"].Networks[1] = rate
	if r := Routes("USDT", venues, now)[0]; r.Network != "tron" || !r.Chosen {
		t.Errorf("chose %+v, want Tron", r)
	}
}

func TestChainsOf(t *testing.T) {
	got := ChainsOf("okx")
	if len(got["USDT"]) != 10 || got["USDT"][1] != "USDT-TRC20" || len(got["USDC"]) != 9 {
		t.Errorf("okx's chains = %v", got)
	}
}
