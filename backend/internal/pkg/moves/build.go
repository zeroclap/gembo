package moves

import (
	"errors"
	"fmt"

	"github.com/zeroclap/gembo/internal/domain"
)

// SendSteps are the calls that the steps of a plan in send mode are, each with
// the account whose transfer key makes it. accounts are the user's by id, and
// hasKey says whether there is a transfer key of one. An error joins a
// MissingKey for every account that lacks one, or is of a step Gembo cannot
// send.
func SendSteps(plan []domain.TransferStep, accounts map[string]domain.VenueAccount,
	hasKey func(accountID string) bool) ([]domain.SendStep, error) {
	var out []domain.SendStep
	var errs []error
	missing := map[string]bool{}
	for _, p := range plan {
		from, ok := accounts[p.From.AccountID]
		to, ok2 := accounts[p.To.AccountID]
		if !ok || !ok2 {
			return nil, fmt.Errorf("step %d names an account that is not connected", p.N)
		}
		if p.Kind != domain.TransferStepWallet && p.Kind != domain.TransferStepAccount {
			return nil, fmt.Errorf("step %d is not one Gembo sends", p.N)
		}
		key, _, err := Sender(p.Kind, Ends{From: from, To: to}, hasKey)
		var no MissingKey
		switch {
		case errors.As(err, &no):
			if !missing[no.Account.ID] {
				missing[no.Account.ID] = true
				errs = append(errs, no)
			}
		case err != nil:
			return nil, err
		}
		out = append(out, domain.SendStep{
			N: p.N, Kind: p.Kind, ExchangeID: from.ExchangeID, FromAccountID: from.ID, FromWallet: p.From.Wallet,
			ToAccountID: to.ID, ToWallet: p.To.Wallet, Amount: p.Amount, KeyAccountID: key, State: domain.SendPlanned,
		})
	}
	return out, errors.Join(errs...)
}
