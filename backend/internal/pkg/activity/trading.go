package activity

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/reconcile"
)

// Books is what the trading rows are made of.
type Books struct {
	Entries []domain.LedgerEntry
	// Movements are the accounts' movements around the same time: a ledger row
	// that is one of them is the move's row, not trading's.
	Movements []domain.Movement
	// AccountOf is the account of each credential whose account is known.
	AccountOf map[string]string
	Coverage  []domain.LedgerCoverage
}

// book is whose ledger a row is of: an account, or a key whose account is not
// known.
type book struct{ account, credential string }

func (b Books) bookOf(credentialID string) book {
	if account := b.AccountOf[credentialID]; account != "" {
		return book{account: account}
	}
	return book{credential: credentialID}
}

// Trading makes a row of what each account's ledger moved in a coin on a UTC day.
// Two keys of one account read the same ledger, whose rows count once.
func Trading(b Books, now time.Time) []domain.Activity {
	entries := map[book][]domain.LedgerEntry{}
	seen := map[book]map[string]bool{}
	for _, e := range b.Entries {
		of := b.bookOf(e.CredentialID)
		if seen[of] == nil {
			seen[of] = map[string]bool{}
		}
		if !seen[of][e.Key] {
			seen[of][e.Key] = true
			entries[of] = append(entries[of], e)
		}
	}
	movements := map[string][]domain.Movement{}
	for _, m := range b.Movements {
		movements[m.AccountID] = append(movements[m.AccountID], m)
	}
	spans := map[book][]Span{}
	for _, c := range b.Coverage {
		of := b.bookOf(c.CredentialID)
		spans[of] = append(spans[of], Span{c.From, c.To})
	}

	type day struct{ day, coin string }
	rows := []domain.Activity{}
	for of, ledger := range entries {
		slices.SortFunc(ledger, func(a, b domain.LedgerEntry) int {
			return cmp.Or(a.At.Compare(b.At), strings.Compare(a.Key, b.Key))
		})
		_, trading := reconcile.SplitMoved(ledger, movements[of.account])
		days := map[day]*domain.Activity{}
		for _, e := range trading {
			key := day{e.At.UTC().Format(time.DateOnly), e.Currency}
			row := days[key]
			if row == nil {
				row = &domain.Activity{Kind: domain.ActivityTrading, Coin: e.Currency, Status: domain.MovementDone, Trading: &domain.TradingDay{
					AccountID: of.account, CredentialID: of.credential, ExchangeID: e.ExchangeID, Day: key.day,
				}}
				days[key] = row
			}
			row.At = e.At
			t := row.Trading
			t.PricePnL, t.Funding, t.Fee, t.Other = t.PricePnL.Add(e.PricePnL), t.Funding.Add(e.Funding), t.Fee.Add(e.Fee), t.Other.Add(e.Other())
		}
		for key, row := range days {
			t := row.Trading
			if allZero(t.PricePnL, t.Funding, t.Fee, t.Other) {
				continue
			}
			row.Amount = t.PricePnL.Add(t.Funding).Add(t.Fee)
			row.ValueUSD = valueUSD(row.Coin, row.Amount)
			start, err := time.Parse(time.DateOnly, key.day)
			end := start.AddDate(0, 0, 1)
			t.Whole = err == nil && !end.After(now) && len(uncovered(start, end, spans[of])) == 0
			rows = append(rows, *row)
		}
	}
	return rows
}

func allZero(values ...decimal.Decimal) bool {
	return !slices.ContainsFunc(values, func(d decimal.Decimal) bool { return !d.IsZero() })
}
