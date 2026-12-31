package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const accountsUsage = `Usage:
  gembo accounts list                                     the accounts at the venues, their keys and what each can do
  gembo accounts set [-label L] [-kind K] [-master ID] [-venue-name N] ID
                                                          name an account, or say what its venue does not
  gembo accounts keys add -exchange E -title T [-master-of ID]
                                                          store a read-only key
  gembo accounts keys remove KEY_ID                       forget a read-only key
  gembo accounts transfer-keys add -account ID -title T   store the key that may move money of an account
  gembo accounts transfer-keys remove KEY_ID              forget a transfer key
`

const (
	venueAccountsPath = "/v1/account/venue-accounts"
	venueKeysPath     = "/v1/account/venue-keys"
)

// readKeyExchanges are the exchanges the API takes a read-only key for.
var readKeyExchanges = []string{"binance", "bybit", "okx"}

func (a *app) accounts(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("accounts needs a subcommand\n\n%s", accountsUsage)
	}
	switch sub, rest := args[0], args[1:]; sub {
	case "list":
		return a.accountsList(ctx, rest)
	case "set":
		return a.accountsSet(ctx, rest)
	case "keys":
		if len(rest) > 0 && rest[0] == "add" {
			return a.accountsKeysAdd(ctx, rest[1:])
		}
		if len(rest) > 0 && rest[0] == "remove" {
			return a.accountsKeysRemove(ctx, rest[1:])
		}
		return usagef("accounts keys takes add or remove\n\n%s", accountsUsage)
	case "transfer-keys":
		if len(rest) > 0 && rest[0] == "add" {
			return a.transferKeysAdd(ctx, rest[1:])
		}
		if len(rest) > 0 && rest[0] == "remove" {
			return a.transferKeysRemove(ctx, rest[1:])
		}
		return usagef("accounts transfer-keys takes add or remove\n\n%s", accountsUsage)
	default:
		return usagef("unknown accounts subcommand %q\n\n%s", sub, accountsUsage)
	}
}

func (a *app) readAccounts(ctx context.Context) ([]VenueAccount, json.RawMessage, error) {
	raw, err := a.call(ctx, http.MethodGet, venueAccountsPath, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var accounts []VenueAccount
	if err := json.Unmarshal(raw, &accounts); err != nil {
		return nil, nil, fmt.Errorf("read accounts: %w", err)
	}
	return accounts, raw, nil
}

// accountName is how an account is told from another.
func accountName(exchange, label, uid string) string {
	if label == "" {
		label = uid
	}
	return clean(exchange) + " " + orDash(label)
}

// allowed is what a venue says of a permission: no answer is not a no.
func allowed(b *bool) string {
	if b == nil {
		return "not stated"
	}
	return yesNo(*b)
}

// checkText is the check of a key in a few words.
func checkText(c *KeyCheck) string {
	if c == nil {
		return "not checked yet"
	}
	text := strings.ReplaceAll(clean(c.Status), "_", " ")
	if c.Reason != "" {
		text += ": " + clean(c.Reason)
	}
	return text
}

func printKey(out *bytes.Buffer, what, id, title string, c *KeyCheck) {
	fmt.Fprintf(out, "  %s %s (%s): %s\n", what, orDash(title), clean(id), checkText(c))
	if c == nil {
		return
	}
	if c.Status == KeyCheckOK {
		fmt.Fprintf(out, "    may read %s, trade %s, move between wallets %s, between accounts %s, withdraw %s; tied to an address: %s; expires: %s\n",
			allowed(c.Read), allowed(c.Trade), allowed(c.MoveWallets), allowed(c.MoveAccounts), allowed(c.Withdraw), allowed(c.IPRestricted), expiry(c))
	}
	for _, w := range c.Warnings {
		fmt.Fprintf(out, "    WARNING: %s\n", clean(w))
	}
}

func expiry(c *KeyCheck) string {
	if c.ExpiresAt == nil {
		return "not stated"
	}
	return c.ExpiresAt.UTC().Format(time.DateOnly)
}

func (a *app) accountsList(ctx context.Context, args []string) error {
	fs := a.flags("accounts list", "gembo accounts list", "List the accounts at the venues that your keys belong to: kind, master account,\neach key with what the venue says it may do, and what can be done with the\naccount, or why not. An account's number at its venue is shown by its last four\ncharacters only.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("accounts list takes no arguments, not %q", rest[0])
	}
	accounts, raw, err := a.readAccounts(ctx)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	if len(accounts) == 0 {
		a.printf("no account is known on %s yet: a venue names it when a key is checked (%s)\n", a.target, a.command("credentials check"))
		return nil
	}
	var out bytes.Buffer
	for i, acc := range accounts {
		if i > 0 {
			fmt.Fprintln(&out)
		}
		renderAccount(&out, acc)
	}
	a.write(out.Bytes())
	return nil
}

func renderAccount(out *bytes.Buffer, acc VenueAccount) {
	fmt.Fprintf(out, "%s  id %s\n", accountName(acc.ExchangeID, acc.Label, acc.VenueUID), clean(acc.ID))
	kind := clean(acc.Kind)
	if acc.KindSource == FactStated {
		kind += " (as you said)"
	}
	fmt.Fprintf(out, "  number %s, kind %s", orDash(acc.VenueUID), kind)
	if acc.ParentUID != "" {
		fmt.Fprintf(out, ", of master account %s", clean(acc.ParentUID))
		if acc.ParentSource == FactStated {
			fmt.Fprint(out, " (as you said)")
		}
	}
	fmt.Fprintln(out)
	for _, c := range acc.Credentials {
		printKey(out, "credential", c.ID, c.Title, c.Check)
	}
	for _, k := range acc.ReadKeys {
		printKey(out, "read key", k.ID, k.Title, k.Check)
	}
	if acc.TransferKey != nil {
		printKey(out, "transfer key", acc.TransferKey.ID, acc.TransferKey.Title, &acc.TransferKey.Check)
	}
	if acc.VenueName != "" {
		fmt.Fprintf(out, "  the venue calls it %s\n", clean(acc.VenueName))
	}
	tw := newTable(out)
	tw.row("  CAN\tNOW\tKEY ALLOWS\tWHY, AND WHAT WOULD CHANGE IT")
	for _, c := range acc.Capabilities {
		tw.row("  %s\t%s\t%s\t%s", strings.ReplaceAll(clean(c.Name), "_", " "), yesNo(c.Available), allowed(c.KeyAllows), orDash(strings.TrimSpace(c.Reason+" "+c.Enable)))
	}
	tw.flush()
}

const accountsSetDescription = `Name an account, or say what its venue does not state: whether it is a master or
a sub-account, and whose. What you do not give stays as it is. What the venue
states cannot be replaced.

-master takes the ID of another of your accounts at the same venue; -master=""
takes it away.

-venue-name is what the venue calls the account where a transfer goes by name:
the email of a Binance sub-account, or the name of an OKX one. Gembo needs it to
move money between a master account and that sub-account.
`

func (a *app) accountsSet(ctx context.Context, args []string) error {
	var label, kind, master, venueName string
	fs := a.flags("accounts set", "gembo accounts set [-label L] [-kind master|sub|unknown] [-master ID] [-venue-name N] ID", accountsSetDescription)
	fs.StringVar(&venueName, "venue-name", "", "what the venue calls the account in a transfer: a sub-account's email at Binance, its name at OKX")
	fs.StringVar(&label, "label", "", "a name for the account")
	fs.StringVar(&kind, "kind", "", "master, sub or unknown")
	fs.StringVar(&master, "master", "", "the ID of the account it is a sub-account of")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return usagef("accounts set takes one account ID (see accounts list)")
	}
	body := map[string]string{}
	fs.Visit(func(f *flag.Flag) {
		if name := map[string]string{"label": "label", "kind": "kind", "master": "parent_id", "venue-name": "venue_name"}[f.Name]; name != "" {
			body[name] = f.Value.String()
		}
	})
	if len(body) == 0 {
		return usagef("nothing to change: give -label, -kind, -master or -venue-name")
	}
	raw, err := a.call(ctx, http.MethodPut, venueAccountsPath+"/"+url.PathEscape(rest[0]), nil, body)
	if err != nil {
		return fmt.Errorf("change account: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var acc VenueAccount
	if err := json.Unmarshal(raw, &acc); err != nil {
		return fmt.Errorf("read account: %w", err)
	}
	a.printf("Changed on %s:\n", a.target)
	var out bytes.Buffer
	renderAccount(&out, acc)
	a.write(out.Bytes())
	return nil
}

const accountsKeysAddDescription = `Store a key that can only read, to see an account's wallets, networks, addresses
and movements with. It is kept apart from the trading credentials: nothing that
sends an order can use it.

The API asks the venue about the key first, and refuses one that can trade, move
funds or withdraw, or of which the venue does not say that it cannot.

-master-of names the sub-account (its ID, see accounts list) whose master
account the key is of. Bybit shows a sub-account's deposit addresses, and any
withdrawal, to the master account's key only.

The key, the secret and, for OKX, the passphrase are asked for without echo, or
read from standard input with -secrets-stdin, one per line. They are never taken
from a flag or the environment.
`

func (a *app) accountsKeysAdd(ctx context.Context, args []string) error {
	var exchange, title, masterOf string
	var secretsStdin bool
	fs := a.flags("accounts keys add", "gembo accounts keys add -exchange E -title T [-master-of ID] [-secrets-stdin]", accountsKeysAddDescription)
	fs.StringVar(&exchange, "exchange", "", "the exchange: "+strings.Join(readKeyExchanges, ", ")+" (required)")
	fs.StringVar(&title, "title", "", "a name for the key (required)")
	fs.StringVar(&masterOf, "master-of", "", "the ID of the sub-account whose master account the key is of")
	fs.BoolVar(&secretsStdin, "secrets-stdin", false, "read the key, the secret and for OKX the passphrase from standard input, one per line, instead of asking")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	exchange, title = strings.ToLower(strings.TrimSpace(exchange)), strings.TrimSpace(title)
	switch {
	case len(rest) > 0:
		return usagef("accounts keys add takes flags only, not %q", rest[0])
	case !slices.Contains(readKeyExchanges, exchange):
		return usagef("-exchange must be one of %s", strings.Join(readKeyExchanges, ", "))
	case title == "":
		return usagef("-title is required")
	case !secretsStdin && a.p.ReadPassword == nil:
		return usagef("standard input is not a terminal: pass -secrets-stdin")
	}
	if _, err := a.api(); err != nil {
		return err
	}
	a.eprintf("Storing a read-only %s key on %s\n", exchange, a.target)
	secrets := credentialRequest{ExchangeID: exchange}
	if err := a.readCredentialSecrets(&secrets, credentialExchanges[exchange], secretsStdin); err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodPost, venueKeysPath, nil, struct {
		ExchangeID string `json:"exchange_id"`
		Title      string `json:"title"`
		APIKey     string `json:"api_key"`
		APISecret  string `json:"api_secret"`
		Passphrase string `json:"passphrase,omitempty"`
		MasterOf   string `json:"master_of,omitempty"`
	}{exchange, title, secrets.APIKey, secrets.APISecret, secrets.Passphrase, masterOf})
	if err != nil {
		return fmt.Errorf("store read key: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var k VenueKey
	if err := json.Unmarshal(raw, &k); err != nil {
		return fmt.Errorf("read stored key: %w", err)
	}
	a.printf("Stored read key %s on %s: %s, key %s, of account %s.\n", clean(k.ID), a.target, orDash(k.Title), orDash(k.APIKey), clean(k.AccountID))
	var out bytes.Buffer
	printKey(&out, "read key", k.ID, k.Title, k.Check)
	a.write(out.Bytes())
	return nil
}

func (a *app) accountsKeysRemove(ctx context.Context, args []string) error {
	var yes bool
	fs := a.flags("accounts keys remove", "gembo accounts keys remove [-yes] KEY_ID", "Forget a read-only key (its ID is in accounts list). The account and what was read\nof it stay. It does nothing at the venue: revoke the key there.\n")
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return usagef("accounts keys remove takes one key ID")
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	if _, err := a.api(); err != nil {
		return err
	}
	if !yes {
		if err := a.confirm(fmt.Sprintf("Remove the read key %s from %s?", clean(rest[0]), a.target)); err != nil {
			return err
		}
	}
	if _, err := a.call(ctx, http.MethodDelete, venueKeysPath+"/"+url.PathEscape(rest[0]), nil, nil); err != nil {
		return fmt.Errorf("remove read key: %w", err)
	}
	if a.asJSON {
		return a.emit(map[string]any{"key_id": rest[0], "removed": true})
	}
	a.printf("Removed read key %s from %s.\n", clean(rest[0]), a.target)
	return nil
}

const credentialsCheckDescription = `Ask the venue about a stored key now, or about every one: whose account it is of,
what it may do, whether it is tied to an address, and when it expires. What the
venue does not say is shown as not stated. account-data-collector asks again
every hour by itself.

Exits 1 when a key did not pass. A warning, such as of a trading key that can
withdraw, does not change the exit status.
`

func (a *app) credentialsCheck(ctx context.Context, args []string) error {
	fs := a.flags("credentials check", "gembo credentials check [ID]", credentialsCheckDescription)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 1 {
		return usagef("credentials check takes one credential ID, or none for every one")
	}
	ids := rest
	if len(ids) == 0 {
		raw, err := a.call(ctx, http.MethodGet, "/v1/account/credentials", nil, nil)
		if err != nil {
			return err
		}
		var creds []Credential
		if err := json.Unmarshal(raw, &creds); err != nil {
			return fmt.Errorf("read credentials: %w", err)
		}
		for _, c := range creds {
			ids = append(ids, c.ID)
		}
	}
	replies := []json.RawMessage{}
	var out bytes.Buffer
	failed := 0
	for _, id := range ids {
		raw, err := a.call(ctx, http.MethodPost, credentialPath(id)+"/check", nil, nil)
		if err != nil {
			return fmt.Errorf("check credential %s: %w", clean(id), err)
		}
		var c Credential
		if err := json.Unmarshal(raw, &c); err != nil {
			return fmt.Errorf("read checked credential: %w", err)
		}
		replies = append(replies, raw)
		if c.Check == nil || (c.Check.Status != KeyCheckOK && c.Check.Status != KeyCheckNotStated) {
			failed++
		}
		printKey(&out, clean(c.ExchangeID)+" credential", c.ID, c.Title, c.Check)
	}
	switch {
	case a.asJSON:
		if err := a.emit(replies); err != nil {
			return err
		}
	case len(ids) == 0:
		a.printf("no credentials stored on %s\n", a.target)
	default:
		a.write(out.Bytes())
	}
	if failed > 0 {
		a.eprintf("gembo: %d key(s) did not pass\n", failed)
		return errReported
	}
	return nil
}
