// Package activity puts what the venues list of each account into one list: every
// move of money and what each day's trading did (issue #344). It reads nothing
// and decides nothing about money: the list is for keeping track.
//
// The two sides of one transfer are listed by two accounts, and are one row only
// when they fit each other and nothing else. Where more than one fits, none is
// joined, and each row names the others: a wrong join would hide that money left
// the user's accounts.
//
// What fits, the surest first:
//
//   - a withdrawal and a deposit of one coin with the same transaction id, whose
//     address and tag do not differ, the deposit no more than was sent;
//   - a withdrawal and a deposit where one side states no transaction id: the
//     same address and tag, the amount sent or that less the fee, and received
//     within a day of being sent. Without an address nothing is joined;
//   - the two sides of a transfer between accounts at one venue: the venue's id
//     or transaction id of it, or on OKX, which numbers each side by itself, the
//     same amount within a minute.
//
// A failed movement is nobody's other side. Hyperliquid states neither the
// address nor the chain's transaction of its deposits and withdrawals, so a move
// to or from it stays two rows.
package activity

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/networks"
)

const (
	// MatchMargin is how far beyond a period movements are read, so that the other
	// side of one inside it is found.
	MatchMargin = 7 * 24 * time.Hour

	// arrivesWithin is how long after a withdrawal that states no transaction its
	// deposit is looked for, and clockSkew how far before it two venues' clocks
	// may put it.
	arrivesWithin = 24 * time.Hour
	clockSkew     = 5 * time.Minute
	// sidesWithin is how far apart OKX stamps the two sides of one transfer.
	sidesWithin = time.Minute
)

// dollarCoins are worth one each in the value of a row.
var dollarCoins = []string{"USDT", "USDC"}

func valueUSD(coin string, amount decimal.Decimal) decimal.NullDecimal {
	if !slices.Contains(dollarCoins, coin) {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(amount)
}

// pairs is which movements are each other's other side.
type pairs struct {
	movements []domain.Movement
	partner   []int   // -1 is none
	possible  [][]int // those that fit, where more than one does
}

// join pairs the senders with the receivers that fit them, among those no earlier
// rule said anything of. Only two that fit each other and nothing else are joined.
func (p *pairs) join(sends, receives func(domain.Movement) bool, fits func(s, r domain.Movement) bool) {
	open := func(i int) bool { return p.partner[i] < 0 && len(p.possible[i]) == 0 }
	var from, to []int
	for i, m := range p.movements {
		switch {
		case !open(i) || m.Status == domain.MovementFailed:
		case sends(m):
			from = append(from, i)
		case receives(m):
			to = append(to, i)
		}
	}
	found := map[int][]int{}
	for _, s := range from {
		for _, r := range to {
			if fits(p.movements[s], p.movements[r]) {
				found[s], found[r] = append(found[s], r), append(found[r], s)
			}
		}
	}
	for i, others := range found {
		if len(others) == 1 && len(found[others[0]]) == 1 {
			p.partner[i] = others[0]
		} else {
			p.possible[i] = others
		}
	}
}

func kind(k domain.MovementKind) func(domain.Movement) bool {
	return func(m domain.Movement) bool { return m.Kind == k }
}

// sentToAccount and receivedFromAccount are the sides of a transfer between
// accounts, which states the wallet of its own side only.
func sentToAccount(m domain.Movement) bool {
	return m.Kind == domain.MovementAccount && m.FromWallet != "" && m.ToWallet == ""
}

func receivedFromAccount(m domain.Movement) bool {
	return m.Kind == domain.MovementAccount && m.ToWallet != "" && m.FromWallet == ""
}

var hexID = regexp.MustCompile(`^(0x)?[0-9a-fA-F]{32,}$`)

// txKey is a transaction id as two venues would both write it: a hexadecimal one
// is the same in either case, with or without its prefix.
func txKey(id string) string {
	if !hexID.MatchString(id) {
		return id
	}
	return strings.TrimPrefix(strings.ToLower(id), "0x")
}

func addressKey(address string) string {
	if strings.HasPrefix(address, "0x") {
		return strings.ToLower(address)
	}
	return address
}

// differ reports whether both are stated and are not the same.
func differ(a, b string) bool { return a != "" && b != "" && a != b }

func sameTransaction(s, r domain.Movement) bool {
	return s.Coin == r.Coin && s.TxID != "" && txKey(s.TxID) == txKey(r.TxID) &&
		!differ(addressKey(s.Address), addressKey(r.Address)) && !differ(s.Tag, r.Tag) && !r.Amount.GreaterThan(s.Amount)
}

func sameDestination(s, r domain.Movement) bool {
	if s.Coin != r.Coin || (s.TxID != "" && r.TxID != "") {
		return false
	}
	if s.Address == "" || addressKey(s.Address) != addressKey(r.Address) || s.Tag != r.Tag {
		return false
	}
	from, known := networks.ByName(s.ExchangeID, s.Coin, s.Chain)
	if to, ok := networks.ByName(r.ExchangeID, r.Coin, r.Chain); known && ok && from != to {
		return false
	}
	if d := r.At.Sub(s.At); d < -clockSkew || d > arrivesWithin {
		return false
	}
	return r.Amount.Equal(s.Amount) ||
		(s.Fee.Valid && s.FeeCoin == s.Coin && r.Amount.Equal(s.Amount.Sub(s.Fee.Decimal)))
}

// betweenAccounts is what two sides of a transfer at one venue always share.
func betweenAccounts(s, r domain.Movement) bool {
	return s.ExchangeID == r.ExchangeID && s.AccountID != r.AccountID && s.Coin == r.Coin && s.Amount.Equal(r.Amount)
}

func sameTransfer(s, r domain.Movement) bool {
	return betweenAccounts(s, r) && ((s.VenueID != "" && s.VenueID == r.VenueID) || (s.TxID != "" && s.TxID == r.TxID))
}

func sameMoment(s, r domain.Movement) bool {
	return betweenAccounts(s, r) && s.ExchangeID == "okx" && s.At.Sub(r.At).Abs() <= sidesWithin
}

// Moves makes the rows of a user's movements, of every account together.
func Moves(movements []domain.Movement) []domain.Activity {
	p := &pairs{movements: slices.Clone(movements), partner: make([]int, len(movements)), possible: make([][]int, len(movements))}
	slices.SortFunc(p.movements, func(a, b domain.Movement) int {
		return cmp.Or(a.At.Compare(b.At), strings.Compare(a.ID, b.ID))
	})
	for i := range p.partner {
		p.partner[i] = -1
	}
	p.join(kind(domain.MovementWithdrawal), kind(domain.MovementDeposit), sameTransaction)
	p.join(kind(domain.MovementWithdrawal), kind(domain.MovementDeposit), sameDestination)
	p.join(sentToAccount, receivedFromAccount, sameTransfer)
	p.join(sentToAccount, receivedFromAccount, sameMoment)

	rows := []domain.Activity{}
	for i, m := range p.movements {
		j := p.partner[i]
		switch {
		case j < 0:
			row := oneSide(m)
			slices.Sort(p.possible[i])
			for _, other := range p.possible[i] {
				row.PossibleMatches = append(row.PossibleMatches, p.movements[other].ID)
			}
			rows = append(rows, row)
		case m.Kind == domain.MovementWithdrawal || sentToAccount(m):
			rows = append(rows, twoSides(m, p.movements[j]))
		}
	}
	return rows
}

func end(m domain.Movement, wallet string) *domain.ActivityEnd {
	return &domain.ActivityEnd{AccountID: m.AccountID, ExchangeID: m.ExchangeID, Wallet: wallet}
}

func oneSide(m domain.Movement) domain.Activity {
	row := domain.Activity{
		ID: m.ID, Kind: domain.ActivityKind(m.Kind), At: m.At, Coin: m.Coin, Amount: m.Amount, ValueUSD: valueUSD(m.Coin, m.Amount),
		Fee: m.Fee, FeeCoin: m.FeeCoin, Status: m.Status, Origin: domain.OriginExchange, Purpose: m.Purpose,
		Movements: []domain.Movement{m},
	}
	switch m.Kind {
	case domain.MovementWithdrawal:
		row.From = end(m, m.FromWallet)
	case domain.MovementDeposit:
		row.To = end(m, m.ToWallet)
	case domain.MovementWallet:
		row.From, row.To = end(m, m.FromWallet), end(m, m.ToWallet)
	default:
		if m.FromWallet != "" {
			row.From = end(m, m.FromWallet)
		}
		if m.ToWallet != "" {
			row.To = end(m, m.ToWallet)
		}
	}
	return row
}

func twoSides(s, r domain.Movement) domain.Activity {
	row := oneSide(s)
	row.Kind = domain.ActivityAccount
	if s.AccountID == r.AccountID { // sent to the account's own address
		row.Kind = domain.ActivityWallet
	}
	row.From, row.To = end(s, s.FromWallet), end(r, r.ToWallet)
	row.Fee, row.FeeCoin = fee(s, r)
	if r.Status == domain.MovementPending {
		row.Status = domain.MovementPending
	}
	if differ(s.Purpose, r.Purpose) {
		row.Purpose = s.Purpose + "; " + r.Purpose
	} else {
		row.Purpose = cmp.Or(s.Purpose, r.Purpose)
	}
	row.Movements = []domain.Movement{s, r}
	return row
}

// fee is what a transfer cost: what the sender paid, and what was taken on
// arrival. It is null where that cannot be said in one coin.
func fee(s, r domain.Movement) (decimal.NullDecimal, string) {
	switch {
	case !r.Fee.Valid || r.Fee.Decimal.IsZero():
		return s.Fee, s.FeeCoin
	case s.Fee.Valid && s.Fee.Decimal.IsZero():
		return r.Fee, r.FeeCoin
	case s.Fee.Valid && s.FeeCoin == r.FeeCoin:
		return decimal.NewNullDecimal(s.Fee.Decimal.Add(r.Fee.Decimal)), s.FeeCoin
	}
	return decimal.NullDecimal{}, ""
}
