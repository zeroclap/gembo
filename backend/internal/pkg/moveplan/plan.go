// Package moveplan works out how to move a coin from one of a user's accounts to
// another, by hand (issue #382, phase 2 of #344): the networks, the fee, the
// steps and what each account holds afterwards against what its positions need.
// It reads nothing and sends nothing: the operator makes every step at the
// venue.
//
// A plan is not made from what is not known. A wallet of either account that was
// not read, or whose reading is old, an amount the venue does not say can be
// moved, and a network that is not verified each block it, with the reason.
//
// The route of money out of an account, and into one:
//
//   - a withdrawal leaves from one wallet of an account (exitWallet), so what is
//     in another wallet is moved there first;
//   - a sub-account does not withdraw: what leaves it goes through its master
//     account;
//   - two accounts of one venue that are master and sub-account, or two
//     sub-accounts of one master, move money between them, free. Two that are
//     known to be apart go over a network, and two whose relation is not known
//     get no plan until the operator says it;
//   - Aster and Hyperliquid have no deposit address and no list of networks:
//     money goes to and from them by the venue's own bridge from the main
//     wallet, which Gembo does not check.
package moveplan

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginneed"
	"github.com/zeroclap/gembo/internal/pkg/networks"
)

// Account is one of the user's accounts and what was last read of it.
type Account struct {
	domain.VenueAccount
	// Name is how the account is called in a sentence: it holds no more of the
	// venue's id than its last characters.
	Name     string
	Snapshot domain.AccountSnapshot
}

// Input is what a plan is made from.
type Input struct {
	Coin   string
	Amount decimal.Decimal // what leaves the source account
	// FromID and ToID are accounts of Accounts, and the wallets those named or "".
	FromID, FromWallet string
	ToID, ToWallet     string
	Network            string // chosen by the operator, "" for the cheapest

	Accounts []Account
	Networks map[string]domain.VenueNetworks
	Need     marginneed.Result
	// The buffer a user wants over the margin, zero for none.
	BufferAmount, BufferPct decimal.Decimal
	// Open are the transfers followed, whose money is on the way.
	Open []domain.Transfer
	// Declared says that the operator is making the move, or has made it, and
	// wants it followed: balances are not asked about, since they may show it
	// already, and what is wrong with a route is a warning.
	Declared bool
	// Send says that Gembo is to send the move (issue #384): it stays inside one
	// of SendVenues, and each step is one call that names its wallets. A move
	// between two sub-accounts goes through their master account.
	Send bool
	Now  time.Time
}

// End is one end of a plan.
type End struct {
	AccountID  string `json:"account_id"`
	ExchangeID string `json:"exchange_id"`
	Name       string `json:"name"`
	Wallet     string `json:"wallet"`
}

// AccountAfter is what one account holds of the coin before and after the move,
// against what its positions need.
type AccountAfter struct {
	AccountID  string `json:"account_id"`
	ExchangeID string `json:"exchange_id"`
	Name       string `json:"name"`
	// Held and After are totals over the account's wallets, null when not known.
	Held  decimal.NullDecimal `json:"held"`
	After decimal.NullDecimal `json:"after"`
	// Need is the margin of positions, armed deals and entry orders, with the
	// buffer; null when part of it cannot be told.
	Need decimal.NullDecimal `json:"need"`
	// InTransit is what transfers that are followed still bring here.
	InTransit decimal.Decimal `json:"in_transit"`
	// Short says that it holds less than it needs after the move.
	Short bool     `json:"short"`
	Notes []string `json:"notes"`
}

// Plan is how a move is made, or why it cannot be planned.
type Plan struct {
	Coin   string          `json:"coin"`
	Amount decimal.Decimal `json:"amount"`
	From   End             `json:"from"`
	To     End             `json:"to"`
	// Possible says that nothing blocks it, and Blockers what does.
	Possible bool     `json:"possible"`
	Blockers []string `json:"blockers"`
	Warnings []string `json:"warnings"`
	// Network is that of the withdrawal, "" without one.
	Network     string `json:"network"`
	NetworkName string `json:"network_name"`
	// Fee is what the move costs and Arrives what reaches the other account, null
	// where the venue states no fee.
	Fee     decimal.NullDecimal `json:"fee"`
	Arrives decimal.NullDecimal `json:"arrives"`
	// Routes are every route between the two venues for the coin, open or not.
	Routes []networks.Route      `json:"routes"`
	Steps  []domain.TransferStep `json:"steps"`
	After  []AccountAfter        `json:"after"`
	// AddressMissing says that the destination's deposit address was not read.
	AddressMissing bool `json:"address_missing"`
}

// The wallet a venue withdraws from, and that a deposit arrives in.
var exitWallet = map[string]string{
	"binance": domain.WalletSpot,
	"bybit":   domain.WalletFunding,
	"okx":     domain.WalletFunding,
}

// SendVenues are the venues Gembo moves money within.
var SendVenues = []string{"binance", "bybit", "okx"}

// walletVenues have no network and no deposit address: money goes in and out by
// their own bridge from the user's main wallet.
var walletVenues = []string{"aster", "hyperliquid"}

// marginCoins are what perpetuals are margined in: a move of one ends in the
// trading wallet unless another is named.
var marginCoins = []string{"USDT", "USDC"}

type planner struct {
	in   Input
	plan Plan
	from Account
	to   Account
}

// Make works out the plan. The accounts it names must be in Accounts.
func Make(in Input) Plan {
	p := &planner{in: in, plan: Plan{
		Coin: in.Coin, Amount: in.Amount, Blockers: []string{}, Warnings: []string{},
		Routes: []networks.Route{}, Steps: []domain.TransferStep{}, After: []AccountAfter{},
	}}
	var ok bool
	if p.from, ok = p.account(in.FromID); !ok {
		p.block("the source account is not one of yours")
	}
	if p.to, ok = p.account(in.ToID); !ok {
		p.block("the destination account is not one of yours")
	}
	p.plan.From = p.end(p.from, in.FromWallet)
	p.plan.To = p.end(p.to, in.ToWallet)
	if len(p.plan.Blockers) == 0 {
		p.make()
	}
	p.plan.Possible = len(p.plan.Blockers) == 0
	if !p.plan.Possible {
		p.plan.Steps = []domain.TransferStep{}
	}
	return p.plan
}

func (p *planner) account(id string) (Account, bool) {
	i := slices.IndexFunc(p.in.Accounts, func(a Account) bool { return a.ID == id })
	if i < 0 {
		return Account{}, false
	}
	return p.in.Accounts[i], true
}

// byUID is the account of the venue with this venue id, false when the user has
// none connected.
func (p *planner) byUID(exchangeID, uid string) (Account, bool) {
	for _, a := range p.in.Accounts {
		if uid != "" && a.ExchangeID == exchangeID && a.VenueUID == uid {
			return a, true
		}
	}
	return Account{}, false
}

func (p *planner) end(a Account, wallet string) End {
	return End{AccountID: a.ID, ExchangeID: a.ExchangeID, Name: a.Name, Wallet: wallet}
}

func (p *planner) block(format string, args ...any) {
	why := fmt.Sprintf(format, args...)
	if !slices.Contains(p.plan.Blockers, why) {
		p.plan.Blockers = append(p.plan.Blockers, why)
	}
}

func (p *planner) warn(format string, args ...any) {
	if why := fmt.Sprintf(format, args...); !slices.Contains(p.plan.Warnings, why) {
		p.plan.Warnings = append(p.plan.Warnings, why)
	}
}

// refuse blocks a plan for what a move that is already being made can be
// followed in spite of.
func (p *planner) refuse(format string, args ...any) {
	if p.in.Declared {
		p.warn(format, args...)
		return
	}
	p.block(format, args...)
}

func (p *planner) make() {
	if p.from.ID == p.to.ID && (p.in.ToWallet == "" || p.in.ToWallet == p.in.FromWallet) {
		p.block("name another account, or two wallets of one")
		return
	}
	if p.in.Send {
		p.checkSend()
		if len(p.plan.Blockers) > 0 {
			return
		}
	}
	p.checkWallets(p.from, p.in.FromWallet)
	p.checkWallets(p.to, p.in.ToWallet)
	if p.in.Declared {
		if p.from.ID == p.to.ID && p.in.FromWallet == "" {
			p.block("name the wallet it leaves")
			return
		}
	} else if free := p.available(); len(p.plan.Blockers) == 0 && p.in.Amount.GreaterThan(free) {
		p.block("only %s %s can be moved out of %s: the rest is not held, or is held by orders or positions", free, p.in.Coin, p.sourceName())
	}

	switch {
	case p.from.ID == p.to.ID:
		p.gather(p.in.ToWallet)
		p.plan.To.Wallet = p.in.ToWallet
		p.fee(decimal.NewNullDecimal(decimal.Zero))
	case p.in.Send:
		p.send()
	case p.from.ExchangeID == p.to.ExchangeID:
		p.sameVenue()
	default:
		p.betweenVenues()
	}
	if !p.in.Declared {
		p.after()
	}
}

func (p *planner) sourceName() string {
	if p.in.FromWallet != "" {
		return p.from.Name + "'s " + p.in.FromWallet + " wallet"
	}
	return p.from.Name
}

// checkWallets blocks a plan for an account whose balances are not known now,
// or that has no wallet of the name given.
func (p *planner) checkWallets(a Account, named string) {
	if len(a.Snapshot.Wallets) == 0 {
		p.refuse("the wallets of %s have not been read", a.Name)
		return
	}
	if named != "" && !slices.ContainsFunc(a.Snapshot.Wallets, func(w domain.Wallet) bool { return w.Name == named }) {
		p.block("%s has no %s wallet", a.Name, named)
	}
	for _, w := range a.Snapshot.Wallets {
		if w.Known(p.in.Now) {
			continue
		}
		why := w.Problem
		if why == "" {
			why = "the last reading is too old"
		}
		p.refuse("the balance of %s's %s wallet is not known: %s", a.Name, w.Name, why)
	}
}

// freeOf is what a wallet lets out of the coin, false when the venue does not
// say. A wallet that lists no row of the coin holds none.
func freeOf(w domain.Wallet, coin string) (decimal.Decimal, bool) {
	sum := decimal.Zero
	for _, a := range w.Amounts {
		if a.Coin != coin {
			continue
		}
		switch {
		case a.Free.Valid:
			sum = sum.Add(decimal.Max(a.Free.Decimal, decimal.Zero))
		case !a.Total.IsZero():
			return decimal.Zero, false
		}
	}
	return sum, true
}

// available is what can be moved out of the source account, or out of the wallet
// named.
func (p *planner) available() decimal.Decimal {
	sum := decimal.Zero
	for _, w := range p.from.Snapshot.Wallets {
		// What is already in the wallet a move of one account ends in does not move.
		if p.in.FromWallet != "" && w.Name != p.in.FromWallet || p.from.ID == p.to.ID && w.Name == p.in.ToWallet {
			continue
		}
		free, known := freeOf(w, p.in.Coin)
		if !known {
			p.block("how much %s can be moved out of %s's %s wallet is not stated", p.in.Coin, p.from.Name, w.Name)
			continue
		}
		sum = sum.Add(free)
	}
	return sum
}

func (p *planner) fee(fee decimal.NullDecimal) {
	p.plan.Fee = fee
	if fee.Valid {
		p.plan.Arrives = decimal.NewNullDecimal(decimal.Max(p.in.Amount.Sub(fee.Decimal), decimal.Zero))
	}
}

func (p *planner) step(s domain.TransferStep) {
	s.N = len(p.plan.Steps) + 1
	s.Status, s.MovementIDs = domain.StepPlanned, []string{}
	p.plan.Steps = append(p.plan.Steps, s)
}

func endOf(a Account, wallet string) domain.TransferEnd {
	return domain.TransferEnd{AccountID: a.ID, ExchangeID: a.ExchangeID, Wallet: wallet}
}

func venueName(exchangeID string) string {
	switch exchangeID {
	case "okx":
		return "OKX"
	case "":
		return ""
	}
	return strings.ToUpper(exchangeID[:1]) + exchangeID[1:]
}

// checkSend blocks a move Gembo does not send.
func (p *planner) checkSend() {
	switch {
	case p.from.ExchangeID != p.to.ExchangeID:
		p.block("Gembo sends money within one venue only: a move to another venue is made on the venues' own sites (gembo transfers plan)")
	case !slices.Contains(SendVenues, p.from.ExchangeID):
		p.block("Gembo sends no money at %s", venueName(p.from.ExchangeID))
	}
}

// send is a move between two accounts of one venue as Gembo sends it.
func (p *planner) send() {
	venue := p.from.ExchangeID
	var master Account
	throughMaster := false
	switch {
	case p.from.ParentUID != "" && p.from.ParentUID == p.to.VenueUID, p.to.ParentUID != "" && p.to.ParentUID == p.from.VenueUID:
	case p.from.ParentUID != "" && p.from.ParentUID == p.to.ParentUID:
		var connected bool
		if master, connected = p.byUID(venue, p.from.ParentUID); !connected {
			p.block("a move between two sub-accounts goes through their master account, which is not connected")
			return
		}
		throughMaster = true
	case relate(p.from, p.to) == unknownRelation:
		p.block("Gembo does not know whether %s and %s are one master account's: say which is the sub-account of which (gembo accounts set)",
			p.from.Name, p.to.Name)
		return
	default:
		p.block("%s and %s are not one master account's: Gembo moves money between a master account and its sub-accounts only",
			p.from.Name, p.to.Name)
		return
	}
	target := p.in.ToWallet
	if target == "" {
		target = p.landing(venue)
	}
	p.plan.To.Wallet = target
	// The money leaves an account for another from its exit wallet alone, which
	// is never the trading wallet: what takes from that one is a transfer within
	// the account, with its own key, which can read what the account needs.
	exit := exitWallet[venue]
	p.gather(exit)
	p.plan.From.Wallet = exit
	if len(p.plan.Steps) > 0 {
		p.plan.From.Wallet = p.plan.Steps[0].From.Wallet
	}
	if throughMaster {
		p.sendBetween(p.from, master, exit)
		p.sendBetween(master, p.to, target)
	} else {
		p.sendBetween(p.from, p.to, target)
	}
	p.fee(decimal.NewNullDecimal(decimal.Zero))
}

// sendBetween is one call from the exit wallet of an account to another, with the
// wallet step that the venue needs after it.
func (p *planner) sendBetween(from, to Account, toWallet string) {
	landing := toWallet
	// Binance moves nothing between accounts into a funding wallet.
	if from.ExchangeID == "binance" && toWallet == domain.WalletFunding {
		landing = domain.WalletSpot
	}
	p.account2(from, exitWallet[from.ExchangeID], to, landing, p.in.Amount)
	if landing != toWallet {
		p.wallet(to, landing, toWallet, p.in.Amount)
	}
}

// wallet is a move between two wallets of one account. It is followed when it is
// all of the plan.
func (p *planner) wallet(a Account, from, to string, amount decimal.Decimal) {
	p.step(domain.TransferStep{
		Kind: domain.TransferStepWallet, From: endOf(a, from), To: endOf(a, to), Followed: p.from.ID == p.to.ID || p.in.Send,
		Amount:      amount,
		Instruction: fmt.Sprintf("At %s, transfer %s %s from the %s wallet to the %s wallet.", a.Name, amount, p.in.Coin, from, to),
	})
}

// gather moves the amount into a wallet of the source account, from the wallets
// that hold it, when that wallet does not hold enough.
func (p *planner) gather(into string) {
	if p.in.Declared {
		// What the wallets hold now says nothing of where it was: only the wallet
		// named counts.
		if p.in.FromWallet != "" && p.in.FromWallet != into {
			p.wallet(p.from, p.in.FromWallet, into, p.in.Amount)
		}
		return
	}
	remaining := p.in.Amount
	wallets := slices.Clone(p.from.Snapshot.Wallets)
	if p.from.ID == p.to.ID {
		wallets = slices.DeleteFunc(wallets, func(w domain.Wallet) bool { return w.Name == into })
	}
	// The wallet named, or the one the money leaves from, is taken first; then
	// those that hold the most.
	first := into
	if p.in.FromWallet != "" {
		first = p.in.FromWallet
	}
	slices.SortStableFunc(wallets, func(a, b domain.Wallet) int {
		switch {
		case a.Name == first:
			return -1
		case b.Name == first:
			return 1
		}
		x, _ := freeOf(a, p.in.Coin)
		y, _ := freeOf(b, p.in.Coin)
		return y.Cmp(x)
	})
	for _, w := range wallets {
		if p.in.FromWallet != "" && w.Name != p.in.FromWallet {
			continue
		}
		free, _ := freeOf(w, p.in.Coin)
		take := decimal.Min(free, remaining)
		if !take.IsPositive() {
			continue
		}
		remaining = remaining.Sub(take)
		if w.Name != into {
			p.wallet(p.from, w.Name, into, take)
		}
	}
}

// relation is how two accounts of one venue stand to each other.
type relation int

const (
	related relation = iota + 1 // master and sub-account, or two of one master
	apart
	unknownRelation
)

func relate(a, b Account) relation {
	switch {
	case a.ParentUID != "" && a.ParentUID == b.VenueUID, b.ParentUID != "" && b.ParentUID == a.VenueUID,
		a.ParentUID != "" && a.ParentUID == b.ParentUID:
		return related
	}
	known := func(x Account) bool {
		return x.Kind == domain.VenueAccountMaster || x.Kind == domain.VenueAccountSub && x.ParentUID != ""
	}
	if known(a) && known(b) {
		return apart
	}
	return unknownRelation
}

func (p *planner) sameVenue() {
	venue := p.from.ExchangeID
	if slices.Contains(walletVenues, venue) {
		p.block("Gembo plans no move between two wallets at %s", venueName(venue))
		return
	}
	switch relate(p.from, p.to) {
	case related:
		// Binance moves nothing out of a funding wallet to another account.
		source := p.in.FromWallet
		if venue == "binance" {
			p.gather(domain.WalletSpot)
			source = domain.WalletSpot
		}
		target := p.in.ToWallet
		if target == "" {
			target = p.landing(venue)
		}
		p.plan.To.Wallet = target
		p.account2(p.from, source, p.to, target, p.in.Amount)
		p.fee(decimal.NewNullDecimal(decimal.Zero))
	case apart:
		p.chain(p.from, p.to)
	default:
		p.block("Gembo does not know whether %s and %s are one master account's: say which is the sub-account of which (gembo accounts set)",
			p.from.Name, p.to.Name)
	}
}

// account2 is a move between two accounts of one venue.
func (p *planner) account2(from Account, fromWallet string, to Account, toWallet string, amount decimal.Decimal) {
	source := "the " + fromWallet + " wallet of " + from.Name
	if fromWallet == "" {
		source = from.Name
	}
	p.step(domain.TransferStep{
		Kind: domain.TransferStepAccount, From: endOf(from, fromWallet), To: endOf(to, toWallet), Followed: true,
		Amount: amount,
		Instruction: fmt.Sprintf("At %s, transfer %s %s from %s to the %s wallet of %s.",
			venueName(from.ExchangeID), amount, p.in.Coin, source, toWallet, to.Name),
	})
}

// landing is the wallet a move ends in when the operator names none: the trading
// wallet for a coin perpetuals are margined in, else where it arrives.
func (p *planner) landing(venue string) string {
	if slices.Contains(marginCoins, p.in.Coin) {
		return domain.WalletTrading
	}
	return exitWallet[venue]
}

func (p *planner) betweenVenues() {
	switch {
	case slices.Contains(walletVenues, p.from.ExchangeID) && slices.Contains(walletVenues, p.to.ExchangeID):
		p.block("Gembo checks neither side of a move from %s to %s", venueName(p.from.ExchangeID), venueName(p.to.ExchangeID))
	case slices.Contains(walletVenues, p.to.ExchangeID):
		p.toWalletVenue()
	case slices.Contains(walletVenues, p.from.ExchangeID):
		p.fromWalletVenue()
	default:
		p.chain(p.from, p.to)
	}
}

// sender brings the amount to where a withdrawal leaves from, through the master
// account when the source is a sub-account, and returns that account. ok is false
// for a venue Gembo plans no withdrawal from.
func (p *planner) sender() (master Account, ok bool) {
	venue := p.from.ExchangeID
	wallet, ok := exitWallet[venue]
	if !ok {
		p.block("Gembo plans no withdrawal from %s", venueName(venue))
		return Account{}, false
	}
	p.gather(wallet)
	if p.from.Kind != domain.VenueAccountSub {
		if p.from.Kind == domain.VenueAccountUnknown {
			p.warn("Gembo does not know whether %s is a sub-account: a sub-account withdraws through its master account.", p.from.Name)
		}
		return p.from, true
	}
	master, connected := p.byUID(venue, p.from.ParentUID)
	if !connected {
		master = Account{VenueAccount: domain.VenueAccount{ExchangeID: venue}, Name: "its master account at " + venueName(venue)}
		p.warn("The master account of %s is not connected, so Gembo checks and follows nothing at it.", p.from.Name)
	}
	p.account2(p.from, wallet, master, wallet, p.in.Amount)
	return master, true
}

// routeOf picks the route: the one the operator named, or the cheapest open one.
func (p *planner) routeOf() (networks.Route, bool) {
	venues := venueName(p.from.ExchangeID) + " to " + venueName(p.to.ExchangeID)
	for _, venue := range slices.Compact([]string{p.from.ExchangeID, p.to.ExchangeID}) {
		if _, read := p.in.Networks[venue]; !read {
			p.refuse("the networks of %s have not been read", venueName(venue))
			return networks.Route{}, false
		}
	}
	p.plan.Routes = networks.Between(p.in.Coin, p.from.ExchangeID, p.to.ExchangeID, p.in.Networks, p.in.Now)
	var named, chosen *networks.Route
	open := 0
	for i := range p.plan.Routes {
		r := &p.plan.Routes[i]
		if r.Network == p.in.Network && (named == nil || r.Open) {
			named = r
		}
		if r.Chosen {
			chosen = r
		}
		if r.Open {
			open++
		}
	}
	switch {
	case p.in.Network != "" && named == nil:
		p.refuse("%s is not a verified network for %s from %s", p.in.Network, p.in.Coin, venues)
	case p.in.Network != "" && !named.Open:
		p.refuse("%s cannot be used: %s", named.NetworkName, strings.Join(named.Reasons, "; "))
		if p.in.Declared {
			return *named, true
		}
	case p.in.Network != "":
		return *named, true
	case chosen != nil:
		return *chosen, true
	case open > 0:
		p.refuse("no open network from %s states a fee as an amount: name the network to use", venues)
	case len(p.plan.Routes) > 0:
		for _, r := range p.plan.Routes {
			p.refuse("%s cannot be used: %s", r.NetworkName, strings.Join(r.Reasons, "; "))
		}
	default:
		p.refuse("no network is verified for %s from %s", p.in.Coin, venues)
		for _, why := range p.unverified(p.from.ExchangeID) {
			p.refuse("%s", why)
		}
		for _, why := range p.unverified(p.to.ExchangeID) {
			p.refuse("%s", why)
		}
	}
	return networks.Route{}, false
}

// unverified says why the venue's chains of the coin are not verified.
func (p *planner) unverified(venue string) []string {
	var out []string
	found := false
	for _, n := range p.in.Networks[venue].Networks {
		if n.Coin != p.in.Coin {
			continue
		}
		found = true
		if _, why := networks.Identify(venue, n); why != "" {
			out = append(out, fmt.Sprintf("%s's %s: %s", venueName(venue), n.Chain, why))
		}
	}
	if _, read := p.in.Networks[venue]; read && !found {
		out = append(out, venueName(venue)+" lists no network of "+p.in.Coin)
	}
	return out
}

// priced states the fee of a route and checks the amount against its limits.
func (p *planner) priced(r networks.Route) {
	p.plan.Network, p.plan.NetworkName = r.Network, r.NetworkName
	if r.Fee.Valid {
		fee := r.Fee.Decimal
		if r.FeeRate.Valid {
			fee = fee.Add(p.in.Amount.Mul(r.FeeRate.Decimal))
		}
		p.fee(decimal.NewNullDecimal(fee))
	} else {
		p.warn("The fee of %s is not stated, so what arrives is not known.", r.NetworkName)
	}
	arrives := p.in.Amount
	if p.plan.Arrives.Valid {
		arrives = p.plan.Arrives.Decimal
	}
	switch {
	case p.plan.Arrives.Valid && !arrives.IsPositive():
		p.refuse("the fee of %s %s is not below the amount", p.plan.Fee.Decimal, p.in.Coin)
	case r.Min.Valid && arrives.LessThan(r.Min.Decimal):
		p.refuse("%s %s would arrive, below the least %s %s of %s", arrives, p.in.Coin, r.Min.Decimal, p.in.Coin, r.NetworkName)
	case r.Max.Valid && p.in.Amount.GreaterThan(r.Max.Decimal):
		p.refuse("%s %s is over the most %s %s of one withdrawal", p.in.Amount, p.in.Coin, r.Max.Decimal, p.in.Coin)
	}
}

// address is the destination's deposit address for the coin on a chain of its
// venue.
func (p *planner) address(chain string) (domain.DepositAddress, bool) {
	for _, d := range p.to.Snapshot.Addresses {
		if d.Coin == p.in.Coin && d.Chain == chain && d.Address != "" {
			return d, true
		}
	}
	return domain.DepositAddress{}, false
}

// sending says what the withdrawal takes and what arrives.
func (p *planner) sending() string {
	if !p.plan.Fee.Valid {
		return fmt.Sprintf("%s %s leaves the account; the venue shows the fee before you confirm.", p.in.Amount, p.in.Coin)
	}
	return fmt.Sprintf("Send it so that %s %s arrives: %s leaves the account, %s of it the fee.",
		p.plan.Arrives.Decimal, p.in.Coin, p.in.Amount, p.plan.Fee.Decimal)
}

// chain is a withdrawal to a deposit address over a network.
func (p *planner) chain(from, to Account) {
	sender, ok := p.sender()
	if !ok {
		return
	}
	r, ok := p.routeOf()
	switch {
	case ok:
		p.priced(r)
	case !p.in.Declared:
		return
	default:
		// The move is followed by its records, which name no network of ours.
		n, _ := networks.ByID(p.in.Network)
		r = networks.Route{Network: n.ID, NetworkName: n.Name}
		p.plan.Network, p.plan.NetworkName = n.ID, n.Name
	}
	s := domain.TransferStep{
		Kind: domain.TransferStepChain, From: endOf(sender, exitWallet[from.ExchangeID]), To: endOf(to, exitWallet[to.ExchangeID]),
		Network: r.Network, NetworkName: r.NetworkName, Chain: r.FromChain, Contract: r.Contract, NeedsTag: r.NeedsTag, Followed: true,
		Amount: p.in.Amount,
	}
	where := "the deposit address of " + to.Name + " for " + p.in.Coin + " on " + r.ToChain + ", from its deposit page (Gembo has not read it)"
	if d, found := p.address(r.ToChain); found {
		s.Address, s.Tag = d.Address, d.Tag
		where = d.Address
		switch {
		case d.Tag != "":
			where += " with the tag " + d.Tag
		case r.NeedsTag:
			p.warn("%s asks for a tag or memo on %s, and none was read with the address: copy both from its deposit page.", to.Name, r.NetworkName)
		}
	} else {
		p.plan.AddressMissing = true
		if r.NeedsTag {
			where += ", with its tag or memo"
		}
	}
	if r.Contract != "" {
		where += " (token " + r.Contract + ")"
	}
	s.Instruction = fmt.Sprintf("At %s, withdraw %s over %s (%s's %s) to %s. %s",
		sender.Name, p.in.Coin, r.NetworkName, venueName(from.ExchangeID), r.FromChain, where, p.sending())
	p.step(s)
	p.arrive(to)
}

// arrive moves what arrived to the wallet asked for.
func (p *planner) arrive(to Account) {
	arrival := exitWallet[to.ExchangeID]
	target := p.in.ToWallet
	if target == "" {
		target = p.landing(to.ExchangeID)
	}
	p.plan.To.Wallet = target
	if arrival == "" || target == arrival {
		return
	}
	amount := p.in.Amount
	if p.plan.Arrives.Valid {
		amount = p.plan.Arrives.Decimal
	}
	p.step(domain.TransferStep{
		Kind: domain.TransferStepWallet, From: endOf(to, arrival), To: endOf(to, target), Amount: amount,
		Instruction: fmt.Sprintf("At %s, transfer %s %s from the %s wallet, where it arrives, to the %s wallet.", to.Name, amount, p.in.Coin, arrival, target),
	})
}

// walletRoute checks one side of a move to or from a wallet venue: the other
// venue's chain of the coin on the network named.
func (p *planner) walletRoute(venue string, deposit bool) (domain.CoinNetwork, networks.Network, bool) {
	// The side that is checked is the other one's: a deposit there comes from a
	// wallet venue, a withdrawal there goes to one.
	wallet := p.from
	if !deposit {
		wallet = p.to
	}
	switch {
	case p.in.Network == "":
		p.refuse("name the network: Gembo knows none of %s's", venueName(wallet.ExchangeID))
		return domain.CoinNetwork{}, networks.Network{}, false
	case !networks.EVM(p.in.Network):
		p.refuse("%s is not a network a main wallet can use", p.in.Network)
		return domain.CoinNetwork{}, networks.Network{}, false
	case !slices.Contains(networks.Coins, p.in.Coin):
		p.refuse("the contract of %s cannot be compared with anything at %s: Gembo plans only %s to and from it",
			p.in.Coin, venueName(wallet.ExchangeID), strings.Join(networks.Coins, " and "))
		return domain.CoinNetwork{}, networks.Network{}, false
	}
	read, ok := p.in.Networks[venue]
	if !ok {
		p.refuse("the networks of %s have not been read", venueName(venue))
		return domain.CoinNetwork{}, networks.Network{}, false
	}
	if age := p.in.Now.Sub(read.ReadAt); age > networks.FreshFor {
		p.refuse("the networks of %s were last read %s ago", venueName(venue), age.Round(time.Minute))
	}
	for _, n := range read.Networks {
		if n.Coin != p.in.Coin {
			continue
		}
		found, why := networks.Identify(venue, n)
		if why != "" || found.ID != p.in.Network {
			continue
		}
		switch {
		case deposit && !n.Deposit:
			p.refuse("deposits are closed at %s", venueName(venue))
		case !deposit && !n.Withdraw:
			p.refuse("withdrawals are closed at %s", venueName(venue))
		}
		return n, found, true
	}
	p.refuse("%s is not a verified network for %s at %s", p.in.Network, p.in.Coin, venueName(venue))
	return domain.CoinNetwork{}, networks.Network{}, false
}

// masked is the end of an account's id, which for a wallet venue is its main
// wallet's address.
func masked(a Account) string {
	if len(a.VenueUID) <= 4 {
		return "…"
	}
	return "…" + a.VenueUID[len(a.VenueUID)-4:]
}

// toWalletVenue withdraws to the destination's main wallet, from which its owner
// deposits into the venue.
func (p *planner) toWalletVenue() {
	sender, ok := p.sender()
	if !ok {
		return
	}
	n, network, ok := p.walletRoute(p.from.ExchangeID, false)
	switch {
	case ok:
		p.priced(networks.Route{Coin: p.in.Coin, Network: network.ID, NetworkName: network.Name, Fee: n.WithdrawFee,
			FeeRate: n.WithdrawFeeRate, Min: n.WithdrawMin, Max: n.WithdrawMax})
	case !p.in.Declared:
		return
	default:
		network, _ = networks.ByID(p.in.Network)
	}
	p.step(domain.TransferStep{
		Kind: domain.TransferStepChain, From: endOf(sender, exitWallet[p.from.ExchangeID]), To: endOf(p.to, ""),
		Network: network.ID, NetworkName: network.Name, Chain: n.Chain, Followed: true, Amount: p.in.Amount,
		Instruction: fmt.Sprintf("At %s, withdraw %s over %s (%s's %s) to your main wallet %s. %s",
			sender.Name, p.in.Coin, network.Name, venueName(p.from.ExchangeID), n.Chain, masked(p.to), p.sending()),
	})
	amount := p.in.Amount
	if p.plan.Arrives.Valid {
		amount = p.plan.Arrives.Decimal
	}
	p.step(domain.TransferStep{
		Kind: domain.TransferStepBridge, From: endOf(p.to, ""), To: endOf(p.to, ""), Network: network.ID, NetworkName: network.Name, Followed: true,
		Amount: amount,
		Instruction: fmt.Sprintf("Deposit %s %s from your main wallet %s into %s over %s, as %s's site says.",
			amount, p.in.Coin, masked(p.to), venueName(p.to.ExchangeID), network.Name, venueName(p.to.ExchangeID)),
	})
	p.warn("Gembo checks nothing of %s's side: see that it takes %s over %s before you send.", venueName(p.to.ExchangeID), p.in.Coin, network.Name)
}

// fromWalletVenue withdraws from the venue to its main wallet, and sends from
// there to the destination's deposit address.
func (p *planner) fromWalletVenue() {
	n, network, ok := p.walletRoute(p.to.ExchangeID, true)
	switch {
	case ok:
	case !p.in.Declared:
		return
	default:
		network, _ = networks.ByID(p.in.Network)
	}
	p.plan.Network, p.plan.NetworkName = network.ID, network.Name
	p.warn("The fees of %s and of your wallet are not known to Gembo, so what arrives is not either.", venueName(p.from.ExchangeID))
	if n.DepositMin.Valid && p.in.Amount.LessThan(n.DepositMin.Decimal) {
		p.refuse("%s %s is below the least deposit of %s", p.in.Amount, p.in.Coin, n.DepositMin.Decimal)
	}
	p.step(domain.TransferStep{
		Kind: domain.TransferStepBridge, From: endOf(p.from, ""), To: endOf(p.from, ""), Network: network.ID, NetworkName: network.Name, Followed: true,
		Amount: p.in.Amount,
		Instruction: fmt.Sprintf("At %s, withdraw %s %s to your main wallet %s over %s.",
			venueName(p.from.ExchangeID), p.in.Amount, p.in.Coin, masked(p.from), network.Name),
	})
	s := domain.TransferStep{
		Kind: domain.TransferStepChain, From: endOf(p.from, ""), To: endOf(p.to, exitWallet[p.to.ExchangeID]),
		Network: network.ID, NetworkName: network.Name, Chain: n.Chain, Followed: true, Amount: p.in.Amount,
	}
	needsTag := n.NeedsTag || networks.NeedsTag(network.ID)
	where := "the deposit address of " + p.to.Name + " for " + p.in.Coin + " on " + n.Chain + ", from its deposit page (Gembo has not read it)"
	if d, found := p.address(n.Chain); found {
		s.Address, s.Tag, where = d.Address, d.Tag, d.Address
	} else {
		p.plan.AddressMissing = true
	}
	s.NeedsTag = needsTag
	s.Instruction = fmt.Sprintf("From your wallet, send the %s over %s to %s.", p.in.Coin, network.Name, where)
	p.step(s)
	p.arrive(p.to)
}

// after says what the accounts of the move hold before and after it.
func (p *planner) after() {
	add := func(a Account, change decimal.NullDecimal) {
		if a.ID == "" || slices.ContainsFunc(p.plan.After, func(x AccountAfter) bool { return x.AccountID == a.ID }) {
			return
		}
		row := AccountAfter{AccountID: a.ID, ExchangeID: a.ExchangeID, Name: a.Name, Notes: []string{}}
		held, known := totalOf(a.Snapshot, p.in.Coin, p.in.Now)
		if known {
			row.Held = decimal.NewNullDecimal(held)
			if change.Valid {
				row.After = decimal.NewNullDecimal(held.Add(change.Decimal))
			}
		}
		need := p.in.Need.Accounts[marginneed.Key{AccountID: a.ID, Coin: p.in.Coin}]
		elsewhere := p.in.Need.Elsewhere[a.ExchangeID]
		row.Notes = append(append(row.Notes, need.Unknown...), elsewhere...)
		if len(row.Notes) == 0 {
			margin := need.Positions.Add(need.Planned)
			row.Need = decimal.NewNullDecimal(marginneed.Buffered(margin, p.in.BufferAmount, p.in.BufferPct))
		}
		for _, t := range p.in.Open {
			if t.Status.Open() && t.Coin == p.in.Coin && t.To.AccountID == a.ID && t.From.AccountID != a.ID {
				coming := t.Amount
				if t.PlannedArrives.Valid {
					coming = t.PlannedArrives.Decimal
				}
				row.InTransit = row.InTransit.Add(coming)
			}
		}
		if row.After.Valid && row.Need.Valid {
			row.Short = row.After.Decimal.LessThan(row.Need.Decimal)
		}
		if row.Short {
			p.warn("After the move %s holds %s %s and needs %s.", a.Name, row.After.Decimal, p.in.Coin, row.Need.Decimal)
		}
		if !row.Need.Valid {
			p.warn("What %s needs is not fully known: %s.", a.Name, strings.Join(row.Notes, "; "))
		}
		p.plan.After = append(p.plan.After, row)
	}
	if p.from.ID == p.to.ID {
		add(p.from, decimal.NewNullDecimal(decimal.Zero))
		return
	}
	add(p.from, decimal.NewNullDecimal(p.in.Amount.Neg()))
	add(p.to, p.plan.Arrives)
}

// totalOf is what an account holds of a coin over its wallets, false when one of
// them is not known now.
func totalOf(s domain.AccountSnapshot, coin string, now time.Time) (decimal.Decimal, bool) {
	if len(s.Wallets) == 0 {
		return decimal.Zero, false
	}
	sum := decimal.Zero
	for _, w := range s.Wallets {
		if !w.Known(now) {
			return decimal.Zero, false
		}
		for _, a := range w.Amounts {
			if a.Coin == coin {
				sum = sum.Add(a.Total)
			}
		}
	}
	return sum, true
}
