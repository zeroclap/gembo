package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

const credentialsUsage = `Usage:
  gembo credentials list                                  the exchange accounts stored for you
  gembo credentials add -exchange E -title T [-default]   store an exchange API key, secret and passphrase
`

// credentialExchanges are the exchanges the API takes a key for, and whether
// each also needs a passphrase. The API checks all of it again, and the backend's
// contract test adds a credential for every exchange it lists, so that a venue
// added there and not here fails there and not in front of an operator.
var credentialExchanges = map[string]bool{
	"binance": false,
	"bybit":   false,
	"gate":    false,
	"okx":     true,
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
	tw.row("ID\tEXCHANGE\tTITLE\tKEY\tDEFAULT\tCREATED")
	for _, c := range creds {
		tw.row("%s\t%s\t%s\t%s\t%s\t%s", clean(c.ID), clean(c.ExchangeID), orDash(c.Title), orDash(c.APIKey), yesNo(c.IsDefault), ts(c.CreatedAt))
	}
	tw.flush()
	a.write(out.Bytes())
	return nil
}

// credentialRequest is the body of POST /v1/account/credentials. It is the only
// place the secrets are held, and it is never printed.
type credentialRequest struct {
	ExchangeID string `json:"exchange_id"`
	Title      string `json:"title"`
	APIKey     string `json:"api_key"`
	APISecret  string `json:"api_secret"`
	Passphrase string `json:"passphrase,omitempty"`
	IsDefault  bool   `json:"is_default"`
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

account-data-collector reads credentials only when it starts, and exits when it
has none: start or restart it after adding the first key, or a new one.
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
	a.println("account-data-collector reads credentials only when it starts, and exits when it has none: start or restart it so that it collects this account.")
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
