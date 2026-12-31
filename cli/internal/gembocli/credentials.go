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
)

const credentialsUsage = `Usage:
  gembo credentials list                                  the exchange accounts stored for you
  gembo credentials add -exchange E -title T [-default]   store an exchange API key, secret and passphrase
  gembo credentials update [-title T] [-default] [-new-key] ID
                                                          change a stored account's title, default flag or key
  gembo credentials check [ID]                            whose account a key is of, and what it may do
  gembo credentials remove ID                             forget a stored account and its key
`

// credentialExchanges are the exchanges the API takes a key for, and whether
// each also needs a passphrase. The API checks all of it again, and the backend's
// contract test adds a credential for every exchange it lists, so that a venue
// added there and not here fails there and not in front of an operator.
var credentialExchanges = map[string]bool{
	"aster":       false,
	"binance":     false,
	"bybit":       false,
	"gate":        false,
	"hyperliquid": false,
	"okx":         true,
	"whitebit":    false,
}

func credentialExchangeNames() string {
	names := make([]string, 0, len(credentialExchanges))
	for name := range credentialExchanges {
		names = append(names, name)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func (a *app) credentials(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("credentials needs a subcommand\n\n%s", credentialsUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return a.credentialsList(ctx, rest)
	case "add":
		return a.credentialsAdd(ctx, rest)
	case "update":
		return a.credentialsUpdate(ctx, rest)
	case "check":
		return a.credentialsCheck(ctx, rest)
	case "remove":
		return a.credentialsRemove(ctx, rest)
	}
	return usagef("unknown credentials subcommand %q\n\n%s", sub, credentialsUsage)
}

func (a *app) credentialsList(ctx context.Context, args []string) error {
	fs := a.flags("credentials list", "gembo credentials list", "List the exchange accounts stored for the signed-in user: id, exchange, title, the\nlast four characters of the key, and which one is the default of its exchange.\nThe API serves no secret, so neither does this. `positions open` takes the id of\na credential with -long-credential and -short-credential.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("credentials list takes no arguments, not %q", rest[0])
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/account/credentials", nil, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var creds []Credential
	if err := json.Unmarshal(raw, &creds); err != nil {
		return fmt.Errorf("read credentials: %w", err)
	}
	if len(creds) == 0 {
		a.printf("no credentials stored on %s: %s\n", a.target, a.command("credentials add -exchange EXCHANGE -title TITLE"))
		return nil
	}
	var out bytes.Buffer
	tw := newTable(&out)
	tw.row("ID\tEXCHANGE\tTITLE\tKEY\tDEFAULT\tCREATED\tCHECK")
	for _, c := range creds {
		tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(c.ID), clean(c.ExchangeID), orDash(c.Title), orDash(c.APIKey), yesNo(c.IsDefault), ts(c.CreatedAt), checkText(c.Check))
	}
	tw.flush()
	for _, c := range creds {
		if c.Check != nil {
			for _, w := range c.Check.Warnings {
				fmt.Fprintf(&out, "WARNING: %s: %s\n", c, clean(w))
			}
		}
	}
	a.write(out.Bytes())
	return nil
}

// credentialRequest is the body of POST /v1/account/credentials and of PUT on
// one of them. It is the only place the secrets are held, and it is never
// printed.
type credentialRequest struct {
	ExchangeID string `json:"exchange_id"`
	Title      string `json:"title"`
	APIKey     string `json:"api_key"`
	APISecret  string `json:"api_secret"`
	Passphrase string `json:"passphrase,omitempty"`
	IsDefault  bool   `json:"is_default"`
	// SameAccount says that a new key is of the stored one's account.
	SameAccount bool `json:"same_account,omitempty"`
}

const credentialsAddDescription = `Store an exchange API key for the signed-in user, for position-manager and
account-data-collector to trade and read the account with. The API encrypts it
at rest and never serves the secret again.

The key, the secret and, for OKX, the passphrase are asked for without echo on
a terminal. They are never taken from a flag or the environment, so none
reaches a shell history, a process list or a child process. For a script,
-secrets-stdin reads them from standard input, one per line, in this order:
the key, the secret, and the passphrase for OKX only:
  printf '%s\n' "$KEY" "$SECRET" | gembo -api prod credentials add -exchange bybit -title "Bybit main" -secrets-stdin

Use a key that may trade and read, and may not withdraw or transfer, and that
only the production address may use.

Aster and Hyperliquid take no key and secret. The key is the address of your main
wallet and the secret is the private key of an API wallet made for it, at
asterdex.com/en/api-wallet or app.hyperliquid.xyz/API. Never give the main
wallet's own private key.

WhiteBIT has no isolated margin: position-manager opens there in cross margin,
unless whitebit is taken out of its trader.cross_margin_exchanges setting. Without the key's
permission to transfer, which it does not need, the account's ledger holds no
transfers.

A running account-data-collector picks the key up within a few seconds.
`

func (a *app) credentialsAdd(ctx context.Context, args []string) error {
	var exchange, title string
	var isDefault, secretsStdin bool
	fs := a.flags("credentials add", "gembo credentials add -exchange E -title T [-default] [-secrets-stdin]", credentialsAddDescription)
	fs.StringVar(&exchange, "exchange", "", "the exchange: "+credentialExchangeNames()+" (required)")
	fs.StringVar(&title, "title", "", "a name for the account, to tell it from another (required)")
	fs.BoolVar(&isDefault, "default", false, "make it the default account of its exchange")
	fs.BoolVar(&secretsStdin, "secrets-stdin", false, "read the key, the secret and for OKX the passphrase from standard input, one per line, instead of asking")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("credentials add takes flags only, not %q", rest[0])
	}
	exchange, title = strings.ToLower(strings.TrimSpace(exchange)), strings.TrimSpace(title)
	needsPassphrase, known := credentialExchanges[exchange]
	switch {
	case exchange == "":
		return usagef("-exchange is required: %s", credentialExchangeNames())
	case !known:
		return usagef("-exchange %q is not one of %s", exchange, credentialExchangeNames())
	case title == "":
		return usagef("-title is required")
	case !secretsStdin && a.p.ReadPassword == nil:
		return usagef("standard input is not a terminal: pass -secrets-stdin")
	}
	// Everything that can fail without the secrets fails before they are asked
	// for: the API to go to, and that there is a session for it.
	if _, err := a.api(); err != nil {
		return err
	}
	// The operator knows where the key goes before typing it.
	a.eprintf("Storing a %s key on %s\n", exchange, a.target)
	req := credentialRequest{ExchangeID: exchange, Title: title, IsDefault: isDefault}
	if err := a.readCredentialSecrets(&req, needsPassphrase, secretsStdin); err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodPost, "/v1/account/credentials", nil, req)
	if err != nil {
		return fmt.Errorf("store credential: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var c Credential
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("read stored credential: %w", err)
	}
	isDefaultNote := ""
	if c.IsDefault {
		isDefaultNote = ", the default of its exchange"
	}
	a.printf("Stored credential %s on %s: %s, %s, key %s%s.\n", clean(c.ID), a.target,
		clean(c.ExchangeID), orDash(c.Title), orDash(c.APIKey), isDefaultNote)
	if c.Check != nil {
		var out bytes.Buffer
		printKey(&out, "credential", c.ID, c.Title, c.Check)
		a.write(out.Bytes())
	}
	a.println("A running account-data-collector picks it up within a few seconds.")
	a.printf("Then check what it sees: %s\n", a.command("balances"))
	return nil
}

// readCredentialSecrets asks for the key, the secret and the passphrase, from
// the terminal or from stdin. None of them is ever part of a message: an error
// says which one was missing and never what was read.
func (a *app) readCredentialSecrets(req *credentialRequest, needsPassphrase, fromStdin bool) error {
	type secret struct {
		name   string
		prompt string
		into   *string
	}
	secrets := []secret{
		{"API key", "API key: ", &req.APIKey},
		{"API secret", "API secret: ", &req.APISecret},
	}
	// These venues' two are wallets, and giving the wrong one must be hard: the
	// main wallet's private key is never asked for.
	if req.ExchangeID == "aster" || req.ExchangeID == "hyperliquid" {
		secrets = []secret{
			{"main wallet address", "Main wallet address: ", &req.APIKey},
			{"API wallet private key", "API wallet private key: ", &req.APISecret},
		}
	}
	if needsPassphrase {
		secrets = append(secrets, secret{"passphrase", "Passphrase: ", &req.Passphrase})
	}
	for _, s := range secrets {
		var value string
		if fromStdin {
			line, err := a.readLine()
			if err != nil {
				return fmt.Errorf("read the %s from standard input: %w", s.name, err)
			}
			value = line
		} else {
			a.eprint(s.prompt)
			v, err := a.p.ReadPassword()
			a.eprintln()
			if err != nil {
				return fmt.Errorf("read the %s: %w", s.name, err)
			}
			value = v
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return fmt.Errorf("no %s given", s.name)
		}
		*s.into = value
	}
	return nil
}

// storedCredential reads the stored account with this ID.
func (a *app) storedCredential(ctx context.Context, id string) (Credential, error) {
	raw, err := a.call(ctx, http.MethodGet, "/v1/account/credentials", nil, nil)
	if err != nil {
		return Credential{}, fmt.Errorf("list credentials: %w", err)
	}
	var creds []Credential
	if err := json.Unmarshal(raw, &creds); err != nil {
		return Credential{}, fmt.Errorf("read credentials: %w", err)
	}
	for _, c := range creds {
		if c.ID == id {
			return c, nil
		}
	}
	return Credential{}, fmt.Errorf("%s is not one of your stored credentials: see %q", clean(id), a.command("credentials list"))
}

func credentialPath(id string) string { return "/v1/account/credentials/" + url.PathEscape(id) }

func oneCredentialID(command string, rest []string) (string, error) {
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return "", usagef("%s takes one credential ID", command)
	}
	return strings.TrimSpace(rest[0]), nil
}

const credentialsUpdateDescription = `Change a stored exchange account: its title, whether it is the default of its
exchange, or its key. What you do not give stays as it is.

-new-key replaces the key. The new key, its secret and, for OKX, its passphrase
are asked for without echo on a terminal, or with -secrets-stdin read from
standard input, one per line in that order. As with credentials add, they are
never taken from a flag or the environment, and never printed.

The new key must be of the same account: positions and the ledger refer to it, so
the API asks the venue and refuses a key of another. Where the venue cannot tell,
-same-account says that you are sure. It never overrides what a venue does say.

position-manager uses a new key from its next call, and account-data-collector
within a few seconds. Neither needs a restart.
`

func (a *app) credentialsUpdate(ctx context.Context, args []string) error {
	var title string
	var isDefault, newKey, secretsStdin, sameAccount bool
	fs := a.flags("credentials update", "gembo credentials update [-title T] [-default[=false]] [-new-key [-secrets-stdin] [-same-account]] ID", credentialsUpdateDescription)
	fs.StringVar(&title, "title", "", "the new title")
	fs.BoolVar(&isDefault, "default", false, "make it the default account of its exchange; -default=false makes it no longer the default")
	fs.BoolVar(&newKey, "new-key", false, "replace the key: ask for the new key, its secret and for OKX its passphrase")
	fs.BoolVar(&secretsStdin, "secrets-stdin", false, "with -new-key, read them from standard input, one per line, instead of asking")
	fs.BoolVar(&sameAccount, "same-account", false, "with -new-key, say that the new key is of the same account, for a venue that cannot tell")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneCredentialID("credentials update", rest)
	if err != nil {
		return err
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	title = strings.TrimSpace(title)
	switch {
	case !given["title"] && !given["default"] && !newKey:
		return usagef("nothing to change: give -title, -default or -new-key")
	case given["title"] && title == "":
		return usagef("-title must not be empty")
	case secretsStdin && !newKey:
		return usagef("-secrets-stdin reads a new key: add -new-key")
	case sameAccount && !newKey:
		return usagef("-same-account is said of a new key: add -new-key")
	case newKey && !secretsStdin && a.p.ReadPassword == nil:
		return usagef("standard input is not a terminal: pass -secrets-stdin")
	}

	stored, err := a.storedCredential(ctx, id)
	if err != nil {
		return err
	}
	// The API requires the title and takes a missing is_default for false, so
	// both are sent back as they are unless they change. An empty key, secret
	// and passphrase keep the stored ones.
	req := credentialRequest{ExchangeID: stored.ExchangeID, Title: stored.Title, IsDefault: stored.IsDefault, SameAccount: sameAccount}
	if given["title"] {
		req.Title = title
	}
	if given["default"] {
		req.IsDefault = isDefault
	}
	if newKey {
		needsPassphrase, known := credentialExchanges[stored.ExchangeID]
		if !known {
			return fmt.Errorf("this gembo does not know what a %s key is made of", clean(stored.ExchangeID))
		}
		// The operator knows where the key goes before typing it.
		a.eprintf("Replacing the key of %s on %s\n", stored, a.target)
		if err := a.readCredentialSecrets(&req, needsPassphrase, secretsStdin); err != nil {
			return err
		}
	}
	raw, err := a.call(ctx, http.MethodPut, credentialPath(stored.ID), nil, req)
	if err != nil {
		return fmt.Errorf("update credential: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var c Credential
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("read updated credential: %w", err)
	}
	isDefaultNote := ""
	if c.IsDefault {
		isDefaultNote = ", the default of its exchange"
	}
	a.printf("Updated credential %s on %s: %s, %s, key %s%s.\n", clean(c.ID), a.target,
		clean(c.ExchangeID), orDash(c.Title), orDash(c.APIKey), isDefaultNote)
	if newKey && c.Check != nil {
		var out bytes.Buffer
		printKey(&out, "credential", c.ID, c.Title, c.Check)
		a.write(out.Bytes())
	}
	return nil
}

const credentialsRemoveDescription = `Forget a stored exchange account and its key. Its stored ledger rows and equity
snapshots are deleted with it. The API refuses to remove an account that a
position refers to, a closed one too. It does nothing at the venue: revoke the
key there.

position-manager and account-data-collector stop using the key without a
restart.
`

func (a *app) credentialsRemove(ctx context.Context, args []string) error {
	var yes bool
	fs := a.flags("credentials remove", "gembo credentials remove [-yes] ID", credentialsRemoveDescription)
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneCredentialID("credentials remove", rest)
	if err != nil {
		return err
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	c, err := a.storedCredential(ctx, id)
	if err != nil {
		return err
	}
	if !yes {
		question := fmt.Sprintf("Its stored ledger rows and equity snapshots are deleted with it.\nRemove the %s credential %s (id %s) from %s?",
			clean(c.ExchangeID), orDash(c.Title), clean(c.ID), a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}
	if _, err := a.call(ctx, http.MethodDelete, credentialPath(c.ID), nil, nil); err != nil {
		return fmt.Errorf("remove credential: %w", err)
	}
	// The API answers with no content, so this is gembo's own result.
	if a.asJSON {
		return a.emit(map[string]any{"credential_id": c.ID, "removed": true})
	}
	a.printf("Removed credential %s from %s.\n", c, a.target)
	return nil
}
