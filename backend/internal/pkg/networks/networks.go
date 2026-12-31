// Package networks says which of a venue's chains is which network, and by which
// of them a coin can go from one venue to another (issues #374 and #382).
//
// Every venue has names of its own for the same network, and a coin sent over
// the wrong one is lost. A network is known by its name at the venue, which is in
// the table. A coin on it is known by more than its name, which two projects can
// share:
//
//   - USDT and USDC (Coins) by the issuer's own contract, which the table holds:
//     what a venue states has to be that contract, or end it;
//   - a network's own coin (BTC on Bitcoin, ETH on Arbitrum) has no contract, and
//     is matched only when the venue states none;
//   - any other coin by the contract two venues state for it: one of them in
//     full, and the other the same or its ending. Two that differ, or two endings,
//     are no route.
//
// A name alone could be reused, and a contract alone is not enough either, since
// a fork of a chain keeps its addresses. A chain that is not in the table, or
// whose coin is not matched, is never an open route.
package networks

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// Coins are the coins whose contracts the table holds. They are followed for
// every account: their deposit addresses are always read.
var Coins = []string{"USDT", "USDC"}

// Venues are the venues between which coins go over public networks.
var Venues = []string{"binance", "bybit", "okx"}

// FreshFor is how old a venue's reading of its networks may be.
const FreshFor = 30 * time.Minute

// network is one network: the venues' names for it, its own coin and the
// contracts of the coins reviewed on it.
type network struct {
	id     string
	name   string
	native string // the network's own coin, which has no contract
	evm    bool   // whose addresses are the same in either case
	tag    bool   // whose deposits at an exchange need a tag or memo too
	// full is the least characters of a whole token contract, 0 where Gembo
	// matches no token and only the network's own coin.
	full  int
	names map[string]string
	// contracts are the issuers' own, except those marked.
	contracts map[string]string
}

// The least characters of a whole contract by kind of address.
const (
	evmContract    = 42 // 0x and 40 hexadecimal digits
	aptosContract  = 42
	tronContract   = 34
	solanaContract = 32
	tonContract    = 48
)

// The contracts were read on 2026-12-29 from the issuers' own lists (tether.to,
// Circle's documentation) and Binance's public list of its networks, which agree
// where both have one. Those marked "Binance" are in Binance's list alone: they
// are bridged tokens, or USDT0, that the issuer does not list as its own.
//
// OKX's names start with the coin ("USDT-TRC20").
//
// The networks listed for their own coin alone, from Bitcoin on, have the names
// the venues' documentation gives them, which have not been read from an account:
// a wrong one means a route is missing, never that one is offered.
var table = []network{
	{id: "ethereum", name: "Ethereum", native: "ETH", evm: true, full: evmContract,
		names: map[string]string{"binance": "ETH", "bybit": "ETH", "okx": "ERC20"}, contracts: map[string]string{
			"USDT": "0xdac17f958d2ee523a2206206994597c13d831ec7", "USDC": "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"}},
	{id: "tron", name: "Tron", native: "TRX", full: tronContract,
		names: map[string]string{"binance": "TRX", "bybit": "TRX", "okx": "TRC20"}, contracts: map[string]string{
			"USDT": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"}},
	{id: "solana", name: "Solana", native: "SOL", full: solanaContract,
		names: map[string]string{"binance": "SOL", "bybit": "SOL", "okx": "Solana"}, contracts: map[string]string{
			"USDT": "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB", "USDC": "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"}},
	{id: "aptos", name: "Aptos", native: "APT", evm: true, full: aptosContract,
		names: map[string]string{"binance": "APT", "bybit": "APTOS", "okx": "Aptos"}, contracts: map[string]string{
			"USDT": "0x357b0b74bc833e95a115ad22604854d6b0fca151cecd94111770e5d6ffc9dc2b", "USDC": "0xbae207659db88bea0cbead6da0ed00aac12edcdda169e591cd41c94180b46f3b"}},
	{id: "ton", name: "TON", native: "TON", tag: true, full: tonContract,
		names: map[string]string{"binance": "TON", "bybit": "TON", "okx": "TON"}, contracts: map[string]string{
			"USDT": "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs"}},
	{id: "avalanche", name: "Avalanche C-Chain", native: "AVAX", evm: true, full: evmContract,
		names: map[string]string{"binance": "AVAXC", "bybit": "CAVAX", "okx": "Avalanche C-Chain"}, contracts: map[string]string{
			"USDT": "0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7", "USDC": "0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e"}},
	{id: "arbitrum", name: "Arbitrum One", native: "ETH", evm: true, full: evmContract,
		names: map[string]string{"binance": "ARBITRUM", "bybit": "ARBI", "okx": "Arbitrum One"}, contracts: map[string]string{
			"USDT": "0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9", // Binance
			"USDC": "0xaf88d065e77c8cc2239327c5edb3a432268e5831"}},
	{id: "optimism", name: "Optimism", native: "ETH", evm: true, full: evmContract,
		names: map[string]string{"binance": "OPTIMISM", "bybit": "OP", "okx": "Optimism"}, contracts: map[string]string{
			"USDT": "0x01bff41798a0bcf287b996046ca68b395dbc1071", // Binance
			"USDC": "0x0b2c639c533813f4aa9d7837caf62653d097ff85"}},
	{id: "polygon", name: "Polygon", native: "POL", evm: true, full: evmContract,
		names: map[string]string{"binance": "MATIC", "bybit": "MATIC", "okx": "Polygon"}, contracts: map[string]string{
			"USDT": "0xc2132d05d31c914a87c6611c10748aeb04b58e8f", // Binance
			"USDC": "0x3c499c542cef5e3811e1192ce70d8cc03d5c3359"}},
	{id: "base", name: "Base", native: "ETH", evm: true, full: evmContract,
		names: map[string]string{"binance": "BASE", "bybit": "BASE", "okx": "Base"}, contracts: map[string]string{
			"USDC": "0x833589fcd6edb6e08f4c7c32d4f71b54bda02913"}},
	{id: "bsc", name: "BNB Smart Chain", native: "BNB", evm: true, full: evmContract,
		names: map[string]string{"binance": "BSC", "bybit": "BSC", "okx": "BSC"}, contracts: map[string]string{
			"USDT": "0x55d398326f99059ff775485246999027b3197955",   // Binance
			"USDC": "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d"}}, // Binance

	// Networks Gembo matches for their own coin alone.
	{id: "bitcoin", name: "Bitcoin", native: "BTC",
		names: map[string]string{"binance": "BTC", "bybit": "BTC", "okx": "Bitcoin"}},
	{id: "litecoin", name: "Litecoin", native: "LTC",
		names: map[string]string{"binance": "LTC", "bybit": "LTC", "okx": "Litecoin"}},
	{id: "dogecoin", name: "Dogecoin", native: "DOGE",
		names: map[string]string{"binance": "DOGE", "bybit": "DOGE", "okx": "Dogecoin"}},
	{id: "bitcoin-cash", name: "Bitcoin Cash", native: "BCH",
		names: map[string]string{"binance": "BCH", "bybit": "BCH", "okx": "BitcoinCash"}},
	{id: "xrp", name: "XRP Ledger", native: "XRP", tag: true,
		names: map[string]string{"binance": "XRP", "bybit": "XRP", "okx": "Ripple"}},
	{id: "stellar", name: "Stellar", native: "XLM", tag: true,
		names: map[string]string{"binance": "XLM", "bybit": "XLM", "okx": "Stellar Lumens"}},
	{id: "cosmos", name: "Cosmos", native: "ATOM", tag: true,
		names: map[string]string{"binance": "ATOM", "bybit": "ATOM", "okx": "Cosmos"}},
	{id: "cardano", name: "Cardano", native: "ADA",
		names: map[string]string{"binance": "ADA", "bybit": "ADA", "okx": "Cardano"}},
	{id: "polkadot", name: "Polkadot", native: "DOT",
		names: map[string]string{"binance": "DOT", "bybit": "DOT", "okx": "Polkadot"}},
}

// reviewed says whether the table holds the coin's contracts, so that nothing
// else a venue states can match it.
func reviewed(coin string) bool { return slices.Contains(Coins, coin) }

// chainName is the venue's name of the coin on the network, "" where the table
// has none.
func (w network) chainName(exchangeID, coin string) string {
	name := w.names[exchangeID]
	if name != "" && exchangeID == "okx" {
		name = coin + "-" + name
	}
	return name
}

// networkOf is the network the venue's name of a chain of the coin is.
func networkOf(exchangeID, coin, chain string) (network, bool) {
	for _, w := range table {
		if name := w.chainName(exchangeID, coin); name != "" && name == chain {
			return w, true
		}
	}
	return network{}, false
}

// contractEnding is the shortest ending of a contract taken for it. Bybit and OKX
// show the last six characters in some replies.
const contractEnding = 6

// Network is a network a chain was found to be.
type Network struct{ ID, Name string }

// Identify says which network a venue's chain is, or why it is not known. For a
// coin whose contract the table does not hold, a token's contract has still to be
// compared with the other venue's, which Routes does.
func Identify(exchangeID string, n domain.CoinNetwork) (Network, string) {
	w, ok := networkOf(exchangeID, n.Coin, n.Chain)
	if !ok {
		return Network{}, "not a network Gembo has verified"
	}
	found := Network{ID: w.id, Name: w.name}
	stated := strings.TrimSpace(n.Contract)
	switch {
	case reviewed(n.Coin):
		want := w.contracts[n.Coin]
		if w.evm {
			want, stated = strings.ToLower(want), strings.ToLower(stated)
		}
		switch {
		case want == "":
			return Network{}, "Gembo knows no contract of " + n.Coin + " on " + w.name
		case stated == "":
			return Network{}, "the venue states no contract to compare"
		case stated == want, len(stated) >= contractEnding && strings.HasSuffix(want, stated):
			return found, ""
		}
		return Network{}, "the venue's contract is not the one Gembo knows on " + w.name
	case n.Coin == w.native:
		if stated != "" {
			return Network{}, "the venue states a token contract for " + w.name + "'s own coin"
		}
		return found, ""
	case w.full == 0:
		return Network{}, "Gembo verifies only " + w.native + " on " + w.name
	case stated == "":
		return Network{}, "the venue states no contract to compare"
	}
	return found, ""
}

// sameCoin is the contract two identified chains of one network share, or why
// they cannot be said to be one coin. The network's own coin has none, and a
// reviewed coin was compared with the table's by Identify.
func sameCoin(w network, coin, a, b string) (contract, why string) {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	switch {
	case reviewed(coin):
		return w.contracts[coin], ""
	case coin == w.native:
		return "", ""
	}
	x, y := a, b
	if w.evm {
		x, y = strings.ToLower(x), strings.ToLower(y)
	}
	whole := func(c string) bool { return len(c) >= w.full }
	switch {
	case !whole(x) && !whole(y):
		return "", "neither venue states the whole contract, so the two cannot be compared"
	case x == y:
		return a, ""
	case whole(x) && !whole(y) && len(y) >= contractEnding && strings.HasSuffix(x, y):
		return a, ""
	case whole(y) && !whole(x) && len(x) >= contractEnding && strings.HasSuffix(y, x):
		return b, ""
	}
	return "", "the two venues state different contracts"
}

// ByName says which network a venue's name of a chain is, and false when the
// table has no such name. A name alone is not proof (see Identify): it is for
// telling two networks apart, never for choosing one to send over.
func ByName(exchangeID, coin, chain string) (Network, bool) {
	w, ok := networkOf(exchangeID, coin, chain)
	return Network{ID: w.id, Name: w.name}, ok
}

// ByID is the network with this id, and false when the table has none.
func ByID(id string) (Network, bool) {
	for _, w := range table {
		if w.id == id {
			return Network{ID: w.id, Name: w.name}, true
		}
	}
	return Network{}, false
}

// EVM says whether an address of the network is one of an Ethereum wallet, so
// that such a wallet can receive on it.
func EVM(id string) bool {
	for _, w := range table {
		if w.id == id {
			return w.evm && w.id != "aptos"
		}
	}
	return false
}

// NeedsTag says whether an exchange asks for a tag or memo beside the address on
// the network.
func NeedsTag(id string) bool {
	return slices.ContainsFunc(table, func(w network) bool { return w.id == id && w.tag })
}

// ChainsOf returns the venue's names of the networks of the reviewed coins, by
// coin, for asking after their deposit addresses.
func ChainsOf(exchangeID string) map[string][]string {
	out := map[string][]string{}
	for _, coin := range Coins {
		for _, w := range table {
			if name := w.chainName(exchangeID, coin); name != "" && w.contracts[coin] != "" {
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
	// Contract is the token's whole contract, empty for a network's own coin and
	// for a route whose two contracts are not one.
	Contract string `json:"contract"`
	Open     bool   `json:"open"`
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
	routes := []Route{}
	for _, from := range Venues {
		for _, to := range Venues {
			if from != to {
				routes = append(routes, Between(coin, from, to, venues, now)...)
			}
		}
	}
	return routes
}

// Between works out every route of a coin from a venue to another, or to another
// account of the same venue.
func Between(coin, from, to string, venues map[string]domain.VenueNetworks, now time.Time) []Route {
	sides := func(venue string) []side {
		if !slices.Contains(Venues, venue) {
			return nil
		}
		var out []side
		for _, n := range venues[venue].Networks {
			if n.Coin != coin {
				continue
			}
			if network, why := Identify(venue, n); why == "" {
				out = append(out, side{venue, network, n})
			}
		}
		return out
	}
	var pair []Route
	for _, f := range sides(from) {
		for _, t := range sides(to) {
			if f.network.ID == t.network.ID {
				pair = append(pair, route(f, t, venues, now))
			}
		}
	}
	choose(pair)
	return pair
}

func route(f, t side, venues map[string]domain.VenueNetworks, now time.Time) Route {
	r := Route{
		Coin: f.Coin, From: f.venue, To: t.venue, Network: f.network.ID, NetworkName: f.network.Name, FromChain: f.Chain, ToChain: t.Chain,
		Reasons: []string{}, Fee: f.WithdrawFee, FeeRate: f.WithdrawFeeRate, Min: f.WithdrawMin, Max: f.WithdrawMax,
		NeedsTag: t.NeedsTag || NeedsTag(f.network.ID),
	}
	if t.DepositMin.Valid && (!r.Min.Valid || t.DepositMin.Decimal.GreaterThan(r.Min.Decimal)) {
		r.Min = t.DepositMin
	}
	if w, ok := networkOf(f.venue, f.Coin, f.Chain); ok {
		contract, why := sameCoin(w, f.Coin, f.Contract, t.Contract)
		r.Contract = contract
		if why != "" {
			r.Reasons = append(r.Reasons, why)
		}
	}
	if !f.Withdraw {
		r.Reasons = append(r.Reasons, "withdrawals are closed at "+f.venue)
	}
	if !t.Deposit {
		r.Reasons = append(r.Reasons, "deposits are closed at "+t.venue)
	}
	for _, venue := range slices.Compact([]string{f.venue, t.venue}) {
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
