// Package venueaccounts says what a key is and what can be done with an account
// (issue #374, phase 1 of #344).
//
// A key is judged on what the venue says of it and on nothing else. What the
// venue does not state stays unknown: it is never taken for a yes, nor for a no.
// A check never holds the venue's id of the account, the key or the venue's
// error text.
package venueaccounts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store"
)

// ExpirySoon is how long before a key expires a check begins to warn.
const ExpirySoon = 14 * 24 * time.Hour

// Inspect asks a venue about a key.
type Inspect func(ctx context.Context, key domain.CredentialKey) (domain.KeyInfo, error)

// CheckOf is the stored form of what a venue said of a key, or of why it did not.
func CheckOf(info domain.KeyInfo, err error, now time.Time) domain.KeyCheck {
	c := domain.KeyCheck{Status: domain.KeyCheckOK, CheckedAt: now.UTC(), Permissions: []string{}, Warnings: []string{}}
	var un base.Unavailable
	switch {
	case errors.As(err, &un):
		c.Status, c.Reason = domain.KeyCheckNotStated, un.Reason
		return c
	case err != nil:
		c.Status, c.Reason = domain.KeyCheckFailed, base.ReadProblem(err)
		return c
	}
	c.Read, c.Trade, c.Withdraw = info.Read, info.Trade, info.Withdraw
	c.MoveWallets, c.MoveAccounts = info.MoveWallets, info.MoveAccounts
	c.IPRestricted, c.ExpiresAt = info.IPRestricted, info.ExpiresAt
	c.Permissions = append(c.Permissions, info.Permissions...)
	return c
}

// Unchecked is the check of a key that nobody has asked about, and why.
func Unchecked(reason string, now time.Time) domain.KeyCheck {
	return domain.KeyCheck{
		Status: domain.KeyCheckUnchecked, Reason: reason, CheckedAt: now.UTC(), Permissions: []string{}, Warnings: []string{},
	}
}

func is(b *bool) bool { return b != nil && *b }

func not(b *bool) bool { return b != nil && !*b }

// TradingWarnings are what an operator should know of a trading key.
func TradingWarnings(c domain.KeyCheck, now time.Time) []string {
	w := []string{}
	if c.Status != domain.KeyCheckOK {
		return w
	}
	if is(c.Withdraw) {
		w = append(w, "This key can withdraw. Gembo never needs that of a trading key: replace it with one that cannot.")
	}
	if not(c.Trade) {
		w = append(w, "This key cannot trade, so no position can be opened or closed with it.")
	}
	return append(w, keyWarnings(c, now)...)
}

// keyWarnings are what is true of any key.
func keyWarnings(c domain.KeyCheck, now time.Time) []string {
	var w []string
	if not(c.IPRestricted) {
		w = append(w, "This key works from any address. Restrict it to the server's at the venue.")
	}
	if c.ExpiresAt != nil {
		switch left := c.ExpiresAt.Sub(now); {
		case left <= 0:
			w = append(w, "This key has expired.")
		case left < ExpirySoon:
			w = append(w, fmt.Sprintf("This key expires on %s.", c.ExpiresAt.UTC().Format(time.DateOnly)))
		}
	}
	return w
}

// ErrNotReadOnly is a key offered for reading that can do more, or that may.
type ErrNotReadOnly struct{ Can string }

func (e ErrNotReadOnly) Error() string { return "the key " + e.Can }

// ReadOnly refuses a key that could move money or trade, and one of which the
// venue does not say that it could not.
func ReadOnly(info domain.KeyInfo) error {
	var can, may []string
	for _, p := range []struct {
		what string
		on   *bool
	}{
		{"withdraw", info.Withdraw}, {"trade", info.Trade},
		{"move funds between wallets", info.MoveWallets}, {"move funds between accounts", info.MoveAccounts},
	} {
		switch {
		case is(p.on):
			can = append(can, p.what)
		case p.on == nil:
			may = append(may, p.what)
		}
	}
	switch {
	case len(can) > 0:
		return ErrNotReadOnly{Can: "can " + strings.Join(can, ", ")}
	case len(may) > 0:
		return ErrNotReadOnly{Can: "may be able to " + strings.Join(may, ", ") + ": the venue does not say"}
	case !is(info.Read):
		return ErrNotReadOnly{Can: "cannot read"}
	}
	return nil
}

// AccountOf is the account a venue named.
func AccountOf(userID, exchangeID string, info domain.KeyInfo) domain.VenueAccount {
	a := domain.VenueAccount{UserID: userID, ExchangeID: exchangeID, VenueUID: info.AccountUID, Kind: info.Kind, ParentUID: info.ParentUID}
	if a.Kind != "" && a.Kind != domain.VenueAccountUnknown {
		a.KindSource = domain.FactFromVenue
	}
	if a.ParentUID != "" {
		a.ParentSource = domain.FactFromVenue
	}
	return a
}

// Checker asks about stored keys and keeps the answers.
type Checker struct {
	Store   store.VenueAccountStore
	Inspect Inspect
	Now     func() time.Time
}

func (c Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// changedAccount is said of a key that a later check found to be another
// account's than the one it was linked to.
const changedAccount = "The venue now names another account for this key than before. Positions opened with it may be on the other one."

// Credential checks a stored trading credential, keeps the check and links the
// credential to its account. cause is the venue's own error, for the log alone.
func (c Checker) Credential(ctx context.Context, cred domain.ExchangeCredential) (check domain.KeyCheck, cause, err error) {
	info, cause := c.Inspect(ctx, cred.Key())
	// A caller that went away says nothing about the key.
	if err := ctx.Err(); err != nil && cause != nil && !errors.Is(err, context.DeadlineExceeded) {
		return check, cause, err
	}
	check = CheckOf(info, cause, c.now())
	check.Warnings = TradingWarnings(check, c.now())
	accountID := ""
	if cause == nil && info.AccountUID != "" {
		account, err := c.Store.SaveVenueAccount(ctx, AccountOf(cred.UserID, cred.ExchangeID, info))
		if err != nil {
			return check, cause, err
		}
		accountID = account.ID
		if cred.VenueAccountID != "" && cred.VenueAccountID != accountID {
			check.Warnings = append(check.Warnings, changedAccount)
		}
	}
	_, err = c.Store.SetCredentialCheck(ctx, cred, accountID, check)
	return check, cause, err
}

// ReadKey checks a stored read key.
func (c Checker) ReadKey(ctx context.Context, key domain.VenueAccountKey) (check domain.KeyCheck, cause, err error) {
	info, cause := c.Inspect(ctx, key.Key())
	if err := ctx.Err(); err != nil && cause != nil && !errors.Is(err, context.DeadlineExceeded) {
		return check, cause, err
	}
	check = CheckOf(info, cause, c.now())
	if cause == nil {
		check.Warnings = ReadKeyWarnings(info, check, c.now())
	}
	return check, cause, c.Store.SetVenueAccountKeyCheck(ctx, key.ID, check)
}

// ReadKeyWarnings are what an operator should know of a read key.
func ReadKeyWarnings(info domain.KeyInfo, check domain.KeyCheck, now time.Time) []string {
	w := []string{}
	if err := ReadOnly(info); err != nil {
		w = append(w, "This key is no longer only a read key: "+err.Error()+".")
	}
	return append(w, keyWarnings(check, now)...)
}
