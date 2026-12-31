// Package rebalance says how far the venues a user set targets for have drifted
// from them in one coin, and which moves would close the gaps (issue #382). It
// reads nothing and sends nothing: the operator makes a move at the venue, if at
// all.
//
// A venue's target is its percentage of what the targeted venues hold together,
// but never below what it needs: the margin of its positions, armed deals and
// entry orders, with the user's buffer. A venue held at its need keeps it, and
// the rest share what is left by their percentages. When they hold less than
// they need together, each target is the need.
//
// A venue has drifted when its gap passes both the percentage of the total and
// the amount the user set, and one that holds less than it needs has drifted
// whatever they are. A move is suggested only where one of its ends has, and
// takes no more than the source lets out without going below its own need. One
// under a tenth of the larger threshold is too small to make and is left out,
// unless it goes to a venue that is short of its need.
//
// Nothing is suggested from what is not known: a targeted venue with a wallet
// that was not read, an amount that is not stated as free, or a need that cannot
// be told stops every suggestion, and the report says which.
//
// Money on the way, by a transfer that is followed, counts for where it goes.
package rebalance

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginneed"
)

var (
	ten     = decimal.NewFromInt(10)
	hundred = decimal.NewFromInt(100)
)

// Defaults are the thresholds of a coin whose settings name none. An amount in
// coins means something else for every coin, so only USDT and USDC have one.
func Defaults(coin string) (pct, amount decimal.Decimal) {
	if dollar(coin) {
		return ten, hundred
	}
	return ten, decimal.Zero
}

func dollar(coin string) bool { return coin == "USDT" || coin == "USDC" }

// Account is one of the user's accounts at a venue.
type Account struct {
	ID         string
	ExchangeID string
	Name       string
	Snapshot   domain.AccountSnapshot
	// Trades says that a trading credential of it is stored.
	Trades bool
}

// Input is what a report of one coin is worked out from.
type Input struct {
	Settings domain.RebalanceSettings
	Accounts []Account
	Need     marginneed.Result
	// Open are the followed transfers.
	Open []domain.Transfer
	Now  time.Time
}

// Venue is one targeted venue.
type Venue struct {
	ExchangeID string          `json:"exchange_id"`
	TargetPct  decimal.Decimal `json:"target_pct"`
	// Held is what its accounts hold of the coin, with what is on the way, Free
	// what can be moved out of them, and Need what they must keep; each null when
	// it is not known.
	Held      decimal.NullDecimal `json:"held"`
	Free      decimal.NullDecimal `json:"free"`
	Need      decimal.NullDecimal `json:"need"`
	InTransit decimal.Decimal     `json:"in_transit"`
	// Target is what it should hold, and Gap what it holds over that, negative
	// when under; null unless every venue is known.
	Target  decimal.NullDecimal `json:"target"`
	Gap     decimal.NullDecimal `json:"gap"`
	Drifted bool                `json:"drifted"`
	// Short says that it holds less than it needs.
	Short bool `json:"short"`
}

// End is one end of a suggested move.
type End struct {
	AccountID  string `json:"account_id"`
	ExchangeID string `json:"exchange_id"`
	Name       string `json:"name"`
}

// Move is a suggested move.
type Move struct {
	From   End             `json:"from"`
	To     End             `json:"to"`
	Amount decimal.Decimal `json:"amount"`
}

// Report is one coin's.
type Report struct {
	Coin string `json:"coin"`
	// Total is what the targeted venues hold together, null when one of them is
	// not known.
	Total  decimal.NullDecimal `json:"total"`
	Venues []Venue             `json:"venues"`
	Moves  []Move              `json:"moves"`
	// Complete says that everything it is made from is known, and Problems what
	// is not.
	Complete bool     `json:"complete"`
	Problems []string `json:"problems"`
	Warnings []string `json:"warnings"`
}

// account is what one account holds of the coin.
type account struct {
	Account
	held, free, need decimal.Decimal
}

// movable is what can leave the account without it going below its need.
func (a account) movable() decimal.Decimal {
	return decimal.Max(decimal.Min(a.free, a.held.Sub(a.need)), decimal.Zero)
}

// Of works out the report of the settings' coin.
func Of(in Input) Report {
	coin := in.Settings.Coin
	out := Report{Coin: coin, Venues: []Venue{}, Moves: []Move{}, Problems: []string{}, Warnings: []string{}}
	var venues []string
	for venue := range in.Settings.Targets {
		venues = append(venues, venue)
	}
	slices.Sort(venues)
	accounts := map[string][]*account{}
	for _, venue := range venues {
		v := Venue{ExchangeID: venue, TargetPct: in.Settings.Targets[venue]}
		held, free, need := decimal.Zero, decimal.Zero, decimal.Zero
		heldKnown, freeKnown, needKnown := true, true, true
		problem := func(format string, args ...any) { out.Problems = append(out.Problems, fmt.Sprintf(format, args...)) }
		found := false
		for _, a := range in.Accounts {
			if a.ExchangeID != venue {
				continue
			}
			found = true
			acc := &account{Account: a}
			if len(a.Snapshot.Wallets) == 0 {
				problem("the wallets of %s have not been read", a.Name)
				heldKnown, freeKnown = false, false
			}
			for _, w := range a.Snapshot.Wallets {
				if !w.Known(in.Now) {
					why := w.Problem
					if why == "" {
						why = "the last reading is too old"
					}
					problem("the balance of %s's %s wallet is not known: %s", a.Name, w.Name, why)
					heldKnown, freeKnown = false, false
					continue
				}
				for _, amount := range w.Amounts {
					if amount.Coin != coin {
						continue
					}
					acc.held = acc.held.Add(amount.Total)
					switch {
					case amount.Free.Valid:
						acc.free = acc.free.Add(decimal.Max(amount.Free.Decimal, decimal.Zero))
					case !amount.Total.IsZero():
						problem("how much %s can be moved out of %s's %s wallet is not stated", coin, a.Name, w.Name)
						freeKnown = false
					}
				}
			}
			n := in.Need.Accounts[marginneed.Key{AccountID: a.ID, Coin: coin}]
			for _, why := range n.Unknown {
				problem("what %s needs is not known: %s", a.Name, why)
				needKnown = false
			}
			if margin := n.Positions.Add(n.Planned); margin.IsPositive() {
				acc.need = marginneed.Buffered(margin, in.Settings.BufferAmount, in.Settings.BufferPct)
			} else {
				acc.need = in.Settings.BufferAmount
			}
			held, free, need = held.Add(acc.held), free.Add(acc.free), need.Add(acc.need)
			accounts[venue] = append(accounts[venue], acc)
		}
		if !found {
			problem("no account at %s is connected", venue)
			heldKnown, freeKnown = false, false
		}
		for _, why := range in.Need.Elsewhere[venue] {
			problem("what %s needs is not known: %s", venue, why)
			needKnown = false
		}
		// What is on the way counts where it goes; while it has not been seen to
		// leave, it is still in the source's balance.
		for _, t := range in.Open {
			if !t.Status.Open() || t.Coin != coin {
				continue
			}
			if t.To.ExchangeID == venue {
				coming := t.Amount
				if t.PlannedArrives.Valid {
					coming = t.PlannedArrives.Decimal
				}
				v.InTransit = v.InTransit.Add(coming)
			}
			if t.From.ExchangeID == venue && t.Status == domain.TransferWaiting {
				v.InTransit = v.InTransit.Sub(t.Amount)
				// What is about to leave is not suggested to be moved again.
				for _, acc := range accounts[venue] {
					if acc.ID == t.From.AccountID {
						acc.free = decimal.Max(acc.free.Sub(t.Amount), decimal.Zero)
						acc.held = acc.held.Sub(t.Amount)
						free = decimal.Max(free.Sub(t.Amount), decimal.Zero)
					}
				}
			}
		}
		if heldKnown {
			v.Held = decimal.NewNullDecimal(held.Add(v.InTransit))
		}
		if freeKnown {
			v.Free = decimal.NewNullDecimal(free)
		}
		if needKnown {
			v.Need = decimal.NewNullDecimal(need)
		}
		out.Venues = append(out.Venues, v)
	}

	total, needed := decimal.Zero, decimal.Zero
	allHeld := true
	for _, v := range out.Venues {
		allHeld = allHeld && v.Held.Valid
		total, needed = total.Add(v.Held.Decimal), needed.Add(v.Need.Decimal)
	}
	if allHeld {
		out.Total = decimal.NewNullDecimal(total)
	}
	out.Complete = len(out.Problems) == 0 && len(out.Venues) > 0
	if !out.Complete {
		return out
	}
	if needed.GreaterThan(total) {
		out.Warnings = append(out.Warnings, fmt.Sprintf("the venues need %s %s together and hold %s: moves only fill what is below its need",
			needed, coin, total))
	}
	setTargets(out.Venues, total, needed)
	places := int32(8)
	if dollar(coin) {
		places = 2
	}
	for i := range out.Venues {
		v := &out.Venues[i]
		gap := v.Held.Decimal.Sub(v.Target.Decimal)
		v.Gap = decimal.NewNullDecimal(gap.RoundDown(places))
		v.Short = v.Held.Decimal.LessThan(v.Need.Decimal)
		v.Drifted = v.Short || gap.Abs().GreaterThan(total.Mul(in.Settings.DriftPct).Div(hundred)) &&
			gap.Abs().GreaterThan(in.Settings.DriftAmount)
	}
	least := decimal.Max(total.Mul(in.Settings.DriftPct).Div(hundred), in.Settings.DriftAmount).Div(ten)
	out.Moves = moves(out.Venues, accounts, least, places)
	for i := range out.Venues {
		v := &out.Venues[i]
		v.Target = decimal.NewNullDecimal(v.Target.Decimal.RoundDown(places))
	}
	return out
}

// setTargets shares the total by the percentages, with each venue's need as its
// floor.
func setTargets(venues []Venue, total, needed decimal.Decimal) {
	if needed.GreaterThanOrEqual(total) {
		for i := range venues {
			venues[i].Target = venues[i].Need
		}
		return
	}
	atNeed := make([]bool, len(venues))
	for {
		left, weights := total, decimal.Zero
		for i, v := range venues {
			if atNeed[i] {
				left = left.Sub(v.Need.Decimal)
			} else {
				weights = weights.Add(v.TargetPct)
			}
		}
		again := false
		for i := range venues {
			v := &venues[i]
			if atNeed[i] {
				v.Target = v.Need
				continue
			}
			target := decimal.Zero
			if weights.IsPositive() {
				target = left.Mul(v.TargetPct).DivRound(weights, 16)
			}
			v.Target = decimal.NewNullDecimal(target)
			if v.Need.Decimal.GreaterThan(target) {
				atNeed[i], again = true, true
			}
		}
		if !again {
			return
		}
	}
}

// moves takes from the venues over their targets to those under, the largest gap
// first. One under least is made only to a venue short of its need.
func moves(venues []Venue, accounts map[string][]*account, least decimal.Decimal, places int32) []Move {
	over, under := map[string]decimal.Decimal{}, map[string]decimal.Decimal{}
	drifted := map[string]bool{}
	for _, v := range venues {
		drifted[v.ExchangeID] = v.Drifted
		if gap := v.Held.Decimal.Sub(v.Target.Decimal); gap.IsPositive() {
			over[v.ExchangeID] = gap
		} else if gap.IsNegative() {
			under[v.ExchangeID] = gap.Neg()
		}
	}
	out := []Move{}
	for {
		var from *account
		var to string
		var amount decimal.Decimal
		best := struct{ lacking, movable decimal.Decimal }{}
		for _, dest := range venues {
			lacking := under[dest.ExchangeID]
			if !lacking.IsPositive() {
				continue
			}
			for _, source := range venues {
				surplus := over[source.ExchangeID]
				if !surplus.IsPositive() || !drifted[source.ExchangeID] && !drifted[dest.ExchangeID] {
					continue
				}
				for _, a := range accounts[source.ExchangeID] {
					take := decimal.Min(a.movable(), surplus, lacking).RoundDown(places)
					if !take.IsPositive() || take.LessThan(least) && !dest.Short {
						continue
					}
					if lacking.GreaterThan(best.lacking) || lacking.Equal(best.lacking) && a.movable().GreaterThan(best.movable) {
						best.lacking, best.movable = lacking, a.movable()
						from, to, amount = a, dest.ExchangeID, take
					}
				}
			}
		}
		if from == nil {
			return out
		}
		target := receiving(accounts[to])
		out = append(out, Move{
			From: End{AccountID: from.ID, ExchangeID: from.ExchangeID, Name: from.Name},
			To:   End{AccountID: target.ID, ExchangeID: target.ExchangeID, Name: target.Name}, Amount: amount,
		})
		from.held, from.free = from.held.Sub(amount), from.free.Sub(amount)
		target.held = target.held.Add(amount)
		over[from.ExchangeID] = over[from.ExchangeID].Sub(amount)
		under[to] = under[to].Sub(amount)
	}
}

// receiving is the account of a venue that money is moved to: the one that lacks
// the most of its need, else one that trades.
func receiving(accounts []*account) *account {
	return slices.MaxFunc(accounts, func(a, b *account) int {
		if c := decimal.Max(a.need.Sub(a.held), decimal.Zero).Cmp(decimal.Max(b.need.Sub(b.held), decimal.Zero)); c != 0 {
			return c
		}
		if a.Trades != b.Trades {
			if a.Trades {
				return 1
			}
			return -1
		}
		return strings.Compare(b.ID, a.ID)
	})
}
