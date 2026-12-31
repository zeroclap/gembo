// Package networks says which of a venue's chains is which network, and by which
// of them a coin can go from one venue to another (issue #374).
//
// Every venue has names of its own for the same network, and a coin sent over
// the wrong one is lost. So a chain is known only when two things agree: its name
// is in the table for that venue, and the token contract the venue states is the
// network's. A name alone could be reused, and a contract alone is not enough
// either, since a fork of a chain keeps its addresses. A chain that is not in the
// table, or whose contract is another, is never a route.
package networks

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// Coins are the coins followed.
var Coins = []string{"USDT", "USDC"}

// Venues are the venues between which coins go over public networks.
var Venues = []string{"binance", "bybit", "okx"}

// FreshFor is how old a venue's reading of its networks may be.
const FreshFor = 30 * time.Minute

// network is one network: the venues' names for it and each coin's contract.
type network struct {
	id    string
	name  string
	evm   bool // whose addresses are the same in either case
	names map[string]string
	// contracts are the issuers' own, except those marked.
	contracts map[string]string
}

// The contracts were read on 2026-12-29 from the issuers' own lists (tether.to,
// Circle's documentation) and Binance's public list of its networks, which agree
// where both have one. Those marked "Binance" are in Binance's list alone: they
// are bridged tokens, or USDT0, that the issuer does not list as its own.
//
// OKX's names start with the coin ("USDT-TRC20").
var table = []network{
	{"ethereum", "Ethereum", true, map[string]string{"binance": "ETH", "bybit": "ETH", "okx": "ERC20"}, map[string]string{
		"USDT": "0xdac17f958d2ee523a2206206994597c13d831ec7", "USDC": "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"}},
	{"tron", "Tron", false, map[string]string{"binance": "TRX", "bybit": "TRX", "okx": "TRC20"}, map[string]string{
		"USDT": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"}},
	{"solana", "Solana", false, map[string]string{"binance": "SOL", "bybit": "SOL", "okx": "Solana"}, map[string]string{
		"USDT": "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB", "USDC": "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"}},
	{"aptos", "Aptos", true, map[string]string{"binance": "APT", "bybit": "APTOS", "okx": "Aptos"}, map[string]string{
		"USDT": "0x357b0b74bc833e95a115ad22604854d6b0fca151cecd94111770e5d6ffc9dc2b", "USDC": "0xbae207659db88bea0cbead6da0ed00aac12edcdda169e591cd41c94180b46f3b"}},
	{"ton", "TON", false, map[string]string{"binance": "TON", "bybit": "TON", "okx": "TON"}, map[string]string{
		"USDT": "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs"}},
	{"avalanche", "Avalanche C-Chain", true, map[string]string{"binance": "AVAXC", "bybit": "CAVAX", "okx": "Avalanche C-Chain"}, map[string]string{
		"USDT": "0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7", "USDC": "0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e"}},
	{"arbitrum", "Arbitrum One", true, map[string]string{"binance": "ARBITRUM", "bybit": "ARBI", "okx": "Arbitrum One"}, map[string]string{
		"USDT": "0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9", // Binance
		"USDC": "0xaf88d065e77c8cc2239327c5edb3a432268e5831"}},
	{"optimism", "Optimism", true, map[string]string{"binance": "OPTIMISM", "bybit": "OP", "okx": "Optimism"}, map[string]string{
		"USDT": "0x01bff41798a0bcf287b996046ca68b395dbc1071", // Binance
		"USDC": "0x0b2c639c533813f4aa9d7837caf62653d097ff85"}},
	{"polygon", "Polygon", true, map[string]string{"binance": "MATIC", "bybit": "MATIC", "okx": "Polygon"}, map[string]string{
		"USDT": "0xc2132d05d31c914a87c6611c10748aeb04b58e8f", // Binance
		"USDC": "0x3c499c542cef5e3811e1192ce70d8cc03d5c3359"}},
	{"base", "Base", true, map[string]string{"binance": "BASE", "bybit": "BASE", "okx": "Base"}, map[string]string{
		"USDC": "0x833589fcd6edb6e08f4c7c32d4f71b54bda02913"}},
	{"bsc", "BNB Smart Chain", true, map[string]string{"binance": "BSC", "bybit": "BSC", "okx": "BSC"}, map[string]string{
		"USDT": "0x55d398326f99059ff775485246999027b3197955",   // Binance
		"USDC": "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d"}}, // Binance
}

// contractEnding is the shortest ending of a contract taken for it. Bybit and OKX
// show the last six characters in some replies.
const contractEnding = 6

// Network is a network a chain was found to be.
type Network struct{ ID, Name string }

// Identify says which network a venue's chain is, or why it is not known.
func Identify(exchangeID string, n domain.CoinNetwork) (Network, string) {
	for _, w := range table {
		name := w.names[exchangeID]
		if exchangeID == "okx" {
			name = n.Coin + "-" + name
		}
		if w.names[exchangeID] == "" || name != n.Chain {
			continue
		}
		want, stated := w.contracts[n.Coin], strings.TrimSpace(n.Contract)
		if w.evm {
			want, stated = strings.ToLower(want), strings.ToLower(stated)
		}
		switch {
		case want == "":
			return Network{}, "Gembo knows no contract of " + n.Coin + " on " + w.name
		case stated == "":
			return Network{}, "the venue states no contract to compare"
		case stated == want, len(stated) >= contractEnding && strings.HasSuffix(want, stated):
			return Network{ID: w.id, Name: w.name}, ""
		}
		return Network{}, "the venue's contract is not the one Gembo knows on " + w.name
	}
	return Network{}, "not a network Gembo has verified"
}

// ByName says which network a venue's name of a chain is, and false when the
// table has no such name. A name alone is not proof (see Identify): it is for
// telling two networks apart, never for choosing one to send over.
func ByName(exchangeID, coin, chain string) (Network, bool) {
	for _, w := range table {
		name := w.names[exchangeID]
		if name == "" {
			continue
		}
		if exchangeID == "okx" {
			name = coin + "-" + name
		}
		if name == chain {
			return Network{ID: w.id, Name: w.name}, true
		}
	}
	return Network{}, false
}

// ChainsOf returns the venue's names of the networks in the table, by coin, for
// asking after their deposit addresses.
func ChainsOf(exchangeID string) map[string][]string {
	out := map[string][]string{}
	for _, coin := range Coins {
		for _, w := range table {
			if name := w.names[exchangeID]; name != "" && w.contracts[coin] != "" {
				if exchangeID == "okx" {
					name = coin + "-" + name
				}
				out[coin] = append(out[coin], name)
			}
		}
	}
	return out
}

// Route is one way for a coin from a venue to another.
type Route struct {
	Coin        string `json:"coin"`
	From        string `json:"from"`
	To          string `json:"to"`
	Network     string `json:"network"`
	NetworkName string `json:"network_name"`
	FromChain   string `json:"from_chain"`
	ToChain     string `json:"to_chain"`
	Open        bool   `json:"open"`
	// Reasons are why it is not open.
	Reasons []string `json:"reasons"`
	// Fee is what the sending venue takes, null where it states none, and FeeRate
	// the part of the amount it takes on top.
	Fee     decimal.NullDecimal `json:"fee"`
	FeeRate decimal.NullDecimal `json:"fee_rate"`
	// Min is the least that both venues take: the greater of the least withdrawal
	// and the least deposit.
	Min      decimal.NullDecimal `json:"min"`
	Max      decimal.NullDecimal `json:"max"`
	NeedsTag bool                `json:"needs_tag"`
	// Chosen marks the open route with the lowest known fee of its pair of venues,
	// and Note says why another was not chosen.
	Chosen bool   `json:"chosen"`
	Note   string `json:"note,omitempty"`
}

type side struct {
	venue   string
	network Network
	domain.CoinNetwork
}

// Routes works out every route of a coin between the venues, open or not. A venue
// with no reading has none.
func Routes(coin string, venues map[string]domain.VenueNetworks, now time.Time) []Route {
	sides := map[string][]side{}
	for _, venue := range Venues {
		for _, n := range venues[venue].Networks {
			if n.Coin != coin {
				continue
			}
			if network, why := Identify(venue, n); why == "" {
				sides[venue] = append(sides[venue], side{venue, network, n})
			}
		}
	}
	routes := []Route{}
	for _, from := range Venues {
		for _, to := range Venues {
			if from == to {
				continue
			}
			var pair []Route
			for _, f := range sides[from] {
				for _, t := range sides[to] {
					if f.network.ID == t.network.ID {
						pair = append(pair, route(f, t, venues, now))
					}
				}
			}
			choose(pair)
			routes = append(routes, pair...)
		}
	}
	return routes
}

func route(f, t side, venues map[string]domain.VenueNetworks, now time.Time) Route {
	r := Route{
		Coin: f.Coin, From: f.venue, To: t.venue, Network: f.network.ID, NetworkName: f.network.Name, FromChain: f.Chain, ToChain: t.Chain,
		Reasons: []string{}, Fee: f.WithdrawFee, FeeRate: f.WithdrawFeeRate, Min: f.WithdrawMin, Max: f.WithdrawMax, NeedsTag: t.NeedsTag,
	}
	if t.DepositMin.Valid && (!r.Min.Valid || t.DepositMin.Decimal.GreaterThan(r.Min.Decimal)) {
		r.Min = t.DepositMin
	}
	if !f.Withdraw {
		r.Reasons = append(r.Reasons, "withdrawals are closed at "+f.venue)
	}
	if !t.Deposit {
		r.Reasons = append(r.Reasons, "deposits are closed at "+t.venue)
	}
	for _, venue := range []string{f.venue, t.venue} {
		if age := now.Sub(venues[venue].ReadAt); age > FreshFor {
			r.Reasons = append(r.Reasons, fmt.Sprintf("%s was last read %s ago", venue, age.Round(time.Minute)))
		}
	}
	r.Open = len(r.Reasons) == 0
	return r
}

// choose marks the cheapest open route. One whose fee is not a fixed, known
// amount is not compared, so it is never the one chosen.
func choose(pair []Route) {
	known := func(r Route) bool { return r.Fee.Valid && (!r.FeeRate.Valid || !r.FeeRate.Decimal.IsPositive()) }
	slices.SortStableFunc(pair, func(a, b Route) int {
		rank := func(r Route) int {
			switch {
			case !r.Open:
				return 2
			case !known(r):
				return 1
			}
			return 0
		}
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		if known(a) && known(b) {
			return a.Fee.Decimal.Cmp(b.Fee.Decimal)
		}
		return 0
	})
	for i := range pair {
		switch r := &pair[i]; {
		case !r.Open:
		case !known(*r):
			r.Note = "its fee is not known as an amount, so it cannot be compared"
		case i == 0:
			r.Chosen = true
		case r.Fee.Decimal.Equal(pair[0].Fee.Decimal):
			r.Note = "costs the same as " + pair[0].NetworkName
		default:
			r.Note = "costs " + r.Fee.Decimal.Sub(pair[0].Fee.Decimal).String() + " " + r.Coin + " more than " + pair[0].NetworkName
		}
	}
}
