// Package moves holds what the api and wallet-manager both ask of a move that
// Gembo sends (issue #384), so that what was shown is what is done: whose
// transfer key sends each step, the call each step is, the digest that a
// confirmation names, and whether the wallet a step takes from keeps what its
// account needs.
package moves

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginneed"
)

// Ends are the accounts of a step. Master is the one of the two that is the other
// one's master account, "" for a step within one account.
type Ends struct {
	From, To domain.VenueAccount
}

// isMasterOf says whether a is the master account of b.
func isMasterOf(a, b domain.VenueAccount) bool {
	return a.ID != b.ID && a.ExchangeID == b.ExchangeID && b.ParentUID != "" && b.ParentUID == a.VenueUID
}

// Sender says whose transfer key sends a step, and whether it is the master
// account's. A step within an account uses its own key. A transfer between a
// master and a sub-account uses the least powerful key that the venue takes for
// it: at Bybit and OKX the sub-account's own towards the master, when it has
// one, else the master's; at Binance the master's alone, since a sub-account's
// key could send only if it could trade.
func Sender(kind domain.TransferStepKind, e Ends, hasKey func(accountID string) bool) (accountID string, byMaster bool, err error) {
	if kind == domain.TransferStepWallet {
		if !hasKey(e.From.ID) {
			return "", false, noKey(e.From)
		}
		return e.From.ID, false, nil
	}
	var master, sub domain.VenueAccount
	switch {
	case isMasterOf(e.From, e.To):
		master, sub = e.From, e.To
	case isMasterOf(e.To, e.From):
		master, sub = e.To, e.From
	default:
		return "", false, errors.New("money moves only between a master account and its sub-accounts")
	}
	if e.From.ID == sub.ID && e.From.ExchangeID != "binance" && hasKey(sub.ID) {
		return sub.ID, false, nil
	}
	if !hasKey(master.ID) {
		return "", false, noKey(master)
	}
	return master.ID, true, nil
}

// MissingKey is a step that no stored transfer key can send.
type MissingKey struct{ Account domain.VenueAccount }

func (m MissingKey) Error() string {
	return "add a transfer key of " + Name(m.Account) + " (gembo accounts transfer-keys add)"
}

func noKey(a domain.VenueAccount) error { return MissingKey{a} }

// Name is how an account is called in a sentence.
func Name(a domain.VenueAccount) string {
	if a.Label != "" {
		return a.Label
	}
	end := a.VenueUID
	if len(end) > 4 {
		end = end[len(end)-4:]
	}
	return a.ExchangeID + " …" + end
}

// Call is the call to a venue that a step is, with the client id of the step.
func Call(step domain.SendStep, coin string, e Ends) domain.InternalMove {
	m := domain.InternalMove{
		Kind: step.Kind, Coin: coin, Amount: step.Amount, FromWallet: step.FromWallet, ToWallet: step.ToWallet,
		FromUID: e.From.VenueUID, ToUID: e.To.VenueUID, ByMaster: step.Kind == domain.TransferStepAccount && step.KeyAccountID != e.From.ID,
		ClientID: step.ClientID, VenueID: step.VenueID,
	}
	if step.SentAt != nil {
		m.SentAt = *step.SentAt
	} else if step.ClaimedAt != nil {
		m.SentAt = *step.ClaimedAt
	}
	if step.Kind == domain.TransferStepAccount {
		m.FromMaster, m.ToMaster = isMasterOf(e.From, e.To), isMasterOf(e.To, e.From)
		if !m.FromMaster {
			m.FromName = e.From.VenueName
		}
		if !m.ToMaster {
			m.ToName = e.To.VenueName
		}
	}
	return m
}

// Digest is what a confirmation of a move names: the coin, and every call that
// is still to be made, with whose key makes it. A plan that has changed since it
// was shown has another digest.
func Digest(coin string, steps []domain.SendStep) string {
	rows := [][]string{}
	for _, s := range steps {
		if s.State == domain.SendCredited {
			continue
		}
		rows = append(rows, []string{fmt.Sprint(s.N), string(s.Kind), s.FromAccountID, s.FromWallet, s.ToAccountID, s.ToWallet,
			s.Amount.String(), s.KeyAccountID})
	}
	body, _ := json.Marshal([]any{coin, rows})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:16])
}

// Need is what an account needs of a coin, with the user's buffer, and why that
// cannot be told.
type Need struct {
	Amount  decimal.Decimal
	Unknown []string
}

// NeedOf picks an account's need out of the margin needed, with the buffer.
func NeedOf(all marginneed.Result, account domain.VenueAccount, coin string, bufferAmount, bufferPct decimal.Decimal) Need {
	n := all.Accounts[marginneed.Key{AccountID: account.ID, Coin: coin}]
	out := Need{Unknown: append(slices.Clone(n.Unknown), all.Elsewhere[account.ExchangeID]...)}
	if len(out.Unknown) == 0 {
		margin := n.Positions.Add(n.Planned)
		out.Amount = marginneed.Buffered(margin, bufferAmount, bufferPct)
	}
	return out
}

// ErrUnread is a wallet that was not read, which a later try may read.
var ErrUnread = errors.New("not read")

// Cover says why a wallet that was just read does not let amount of coin out: it
// is not free, or the trading wallet would hold less than its account needs. A
// balance or a need that cannot be told refuses.
func Cover(account domain.VenueAccount, wallet domain.Wallet, coin string, amount decimal.Decimal, need Need) error {
	name := Name(account)
	if wallet.Problem != "" || wallet.ReadAt == nil {
		return fmt.Errorf("the %s wallet of %s: %w", wallet.Name, name, ErrUnread)
	}
	total, free := decimal.Zero, decimal.Zero
	for _, a := range wallet.Amounts {
		if a.Coin != coin {
			continue
		}
		total = total.Add(a.Total)
		if !a.Free.Valid {
			if !a.Total.IsZero() {
				return fmt.Errorf("the venue does not say how much %s can be moved out of the %s wallet of %s", coin, wallet.Name, name)
			}
			continue
		}
		free = free.Add(decimal.Max(a.Free.Decimal, decimal.Zero))
	}
	if amount.GreaterThan(free) {
		return fmt.Errorf("only %s %s is free in the %s wallet of %s", free, coin, wallet.Name, name)
	}
	if wallet.Name != domain.WalletTrading {
		return nil
	}
	if len(need.Unknown) > 0 {
		return fmt.Errorf("what %s needs cannot be told: %s", name, strings.Join(need.Unknown, "; "))
	}
	if left := total.Sub(amount); left.LessThan(need.Amount) {
		return fmt.Errorf("%s would keep %s %s in its trading wallet and needs %s %s", name, left, coin, need.Amount, coin)
	}
	return nil
}
