package gembocli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"
)

const walletsUsage = `Usage:
  gembo wallets                        what every wallet of every account holds
  gembo wallets history [flags]        every move of money and each day's trading, and what was not read
  gembo wallets purpose ID TEXT        say what a move was for (-clear removes it)
  gembo wallets networks [COIN]        the routes of a coin between venues: open or why not, fee, minimum
  gembo wallets addresses [COIN]       each account's deposit addresses, by verified network
  gembo wallets move -from A -to B -coin C -amount N
                                       have Gembo move it inside a venue, once you confirm
  gembo wallets limits [set|clear]     what your moves are held to
  gembo wallets pause|resume           hold your moves, or let them go on
`

func (a *app) wallets(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "history":
			return a.walletsHistory(ctx, args[1:])
		case "purpose":
			return a.walletsPurpose(ctx, args[1:])
		case "networks":
			return a.walletsNetworks(ctx, args[1:])
		case "addresses":
			return a.walletsAddresses(ctx, args[1:])
		case "move":
			return a.walletsMove(ctx, args[1:])
		case "limits":
			return a.walletsLimits(ctx, args[1:])
		case "pause":
			return a.walletsPause(ctx, args[1:], false)
		case "resume":
			return a.walletsPause(ctx, args[1:], true)
		}
	}
	fs := a.flags("wallets", "gembo wallets", "Show what each wallet of each account holds, as account-data-collector last read\nit, and the sum per coin. Coins are never added together. A wallet that could not\nbe read is unknown, never zero: it is named, it is left out of the sums, and the\ncommand exits 1.\n\n"+walletsUsage)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("unknown wallets subcommand %q\n\n%s", rest[0], walletsUsage)
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/wallets", nil, nil)
	if err != nil {
		return err
	}
	var w Wallets
	if err := json.Unmarshal(raw, &w); err != nil {
		return fmt.Errorf("read wallets: %w", err)
	}
	if a.asJSON {
		if err := a.emit(raw); err != nil {
			return err
		}
	} else {
		var out bytes.Buffer
		renderWallets(&out, w)
		a.write(out.Bytes())
	}
	if !w.Complete {
		a.eprintf("gembo: %d wallet(s) or account(s) are unknown, so the totals are not of everything\n", len(w.Missing))
		return errReported
	}
	return nil
}

// figureOr is a figure, or a word for one that is not known: never a zero.
func figureOr(d decimal.NullDecimal, unknown string) string {
	if !d.Valid {
		return unknown
	}
	return d.Decimal.String()
}

func renderWallets(out *bytes.Buffer, w Wallets) {
	tw := newTable(out)
	tw.row("ACCOUNT\tWALLET\tCOIN\tTOTAL\tFREE\tREAD AT\tSTATE")
	for _, acc := range w.Accounts {
		name := accountName(acc.ExchangeID, acc.Label, acc.VenueUID)
		if len(acc.Wallets) == 0 {
			tw.row("%s\t-\t-\tunknown\tunknown\t-\tnot read", name)
		}
		for _, wallet := range acc.Wallets {
			state := "ok"
			switch {
			case !wallet.Known && wallet.ReadAt != nil:
				state = "UNKNOWN NOW, last seen"
			case !wallet.Known:
				state = "UNKNOWN"
			case wallet.Problem != "":
				state = "last read failed"
			}
			if wallet.Problem != "" {
				state += ": " + clean(wallet.Problem)
			}
			if len(wallet.Amounts) == 0 {
				total := "empty"
				if !wallet.Known {
					total = "unknown"
				}
				tw.row("%s\t%s\t-\t%s\t-\t%s\t%s", name, clean(wallet.Name), total, tsPtr(wallet.ReadAt), state)
			}
			for _, amount := range wallet.Amounts {
				tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s", name, clean(wallet.Name), clean(amount.Coin), amount.Total, figureOr(amount.Free, "not stated"), tsPtr(wallet.ReadAt), state)
			}
		}
	}
	tw.flush()
	if w.Complete {
		fmt.Fprintln(out, "\nTotals:")
	} else {
		fmt.Fprintln(out, "\nTotals of what is known, NOT of everything:")
	}
	tw = newTable(out)
	tw.row("  COIN\tTOTAL\tFREE")
	for _, t := range w.Totals {
		tw.row("  %s\t%s\t%s", clean(t.Coin), t.Total, figureOr(t.Free, "not stated"))
	}
	tw.flush()
	if len(w.Missing) > 0 {
		fmt.Fprintln(out, "Unknown, and in no total:")
		for _, m := range w.Missing {
			fmt.Fprintf(out, "  %s\n", clean(m))
		}
	}
}

const walletsHistoryDescription = `List everything that changed the accounts' balances, newest first: each move of
money, and what each day's trading did to each account.

A move is a deposit, a withdrawal, a transfer between an account's own wallets
("wallet") or between accounts ("account"). A withdrawal and the deposit it
became are one "account" row. Where more than one fits, none is joined, and each
row names the others. Whoever made a move, it is here: Gembo makes none.

A trading row is realized price P&L, funding and fees from a venue's ledger, by
account, coin and UTC day; "partial" is a day that is not over or was not read
whole. VALUE USD counts USDT and USDC one to one and is unknown for other coins.

The last 30 days are listed unless -from says otherwise. Below the list is what
was not read, so that rows may be missing there.
`

func (a *app) walletsHistory(ctx context.Context, args []string) error {
	var account, kind, coin, from, to string
	var limit int
	fs := a.flags("wallets history", "gembo wallets history [-account ID] [-kind K] [-coin C] [-from DAY] [-to DAY] [-limit N]", walletsHistoryDescription)
	fs.StringVar(&account, "account", "", "one account's ID (see accounts list)")
	fs.StringVar(&kind, "kind", "", "deposit, withdrawal, wallet, account or trading")
	fs.StringVar(&coin, "coin", "", "one coin")
	fs.StringVar(&from, "from", "", "from this UTC day, like 2026-12-01 (default 30 days back)")
	fs.StringVar(&to, "to", "", "to this UTC day, inclusive (default today)")
	fs.IntVar(&limit, "limit", 0, "how many rows at most (default 100, at most 1000)")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("wallets history takes flags only, not %q", rest[0])
	}
	q := url.Values{}
	for name, value := range map[string]string{"account": account, "kind": kind, "coin": coin, "from": from, "to": to} {
		if value != "" {
			q.Set(name, value)
		}
	}
	if limit != 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	raw, err := a.call(ctx, http.MethodGet, activityPath, q, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var list ActivityList
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("read activity: %w", err)
	}
	accounts, _, err := a.readAccounts(ctx)
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, acc := range accounts {
		names[acc.ID] = accountName(acc.ExchangeID, acc.Label, acc.VenueUID)
	}
	var out bytes.Buffer
	renderActivity(&out, list, func(accountID, credentialID, exchange string) string {
		switch {
		case names[accountID] != "":
			return names[accountID]
		case accountID != "":
			return clean(exchange) + " " + clean(accountID)
		}
		return clean(exchange) + " (credential " + clean(credentialID) + ")"
	})
	a.write(out.Bytes())
	return nil
}

const activityPath = "/v1/wallets/activity"

// bookNamer says what an account is called, or, when whose account a ledger is
// is not known, which key it was read with.
type bookNamer func(accountID, credentialID, exchange string) string

func renderActivity(out *bytes.Buffer, l ActivityList, name bookNamer) {
	fmt.Fprintf(out, "From %s to %s (UTC):\n", clean(l.From), clean(l.To))
	if len(l.Rows) == 0 {
		fmt.Fprintln(out, "Nothing is listed for what was asked.")
	} else {
		tw := newTable(out)
		tw.row("TIME\tKIND\tFROM\tTO\tAMOUNT\tCOIN\tVALUE USD\tFEE\tMADE\tSTATUS\tID\tDETAIL")
		for _, r := range l.Rows {
			when, from, to := ts(r.At), moveEnd(r, r.From, name), moveEnd(r, r.To, name)
			amount, fee, status := r.Amount.String(), "not stated", r.Status
			if r.Fee.Valid {
				fee = r.Fee.Decimal.String() + " " + clean(r.FeeCoin)
			}
			if t := r.Trading; t != nil {
				when, from, to = clean(t.Day), name(t.AccountID, t.CredentialID, t.ExchangeID), "-"
				amount, fee, status = signed(r.Amount), "-", "settled"
				if !t.Whole {
					status = "partial"
				}
			}
			made := orDash(string(r.Origin))
			if r.Origin == OriginExchange {
				made = "on the exchange"
			}
			tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", when, clean(string(r.Kind)), from, to, amount, clean(r.Coin),
				figureOr(r.ValueUSD, "unknown"), fee, made, clean(status), orDash(r.ID), orDash(detail(r)))
		}
		tw.flush()
	}
	if l.More {
		fmt.Fprintln(out, "There are older rows: raise -limit, or move -to back.")
	}
	if len(l.Gaps) == 0 {
		return
	}
	fmt.Fprintln(out, "\nNot read, so rows may be missing:")
	for _, g := range l.Gaps {
		sources := make([]string, len(g.Sources))
		for i, s := range g.Sources {
			sources[i] = sourceName(s)
		}
		line := fmt.Sprintf("  %s: %s from %s to %s", name(g.AccountID, g.CredentialID, g.ExchangeID), strings.Join(sources, ", "), ts(g.From), ts(g.To))
		if g.Reason != "" {
			line += " (" + clean(g.Reason) + ")"
		}
		fmt.Fprintln(out, line)
	}
}

// moveEnd is a side of a move: an account and its wallet, or what is said of a
// side that is none of the user's or not known.
func moveEnd(r Activity, end *ActivityEnd, name bookNamer) string {
	switch {
	case end != nil && end.Wallet != "":
		return name(end.AccountID, "", end.ExchangeID) + " " + clean(end.Wallet)
	case end != nil:
		return name(end.AccountID, "", end.ExchangeID)
	case len(r.PossibleMatches) > 0:
		return "undecided"
	case r.Kind == ActivityAccount:
		return "another account"
	}
	return "outside"
}

func sourceName(k ActivityKind) string {
	switch k {
	case ActivityDeposit:
		return "deposits"
	case ActivityWithdrawal:
		return "withdrawals"
	case ActivityWallet:
		return "moves between wallets"
	case ActivityAccount:
		return "moves between accounts"
	}
	return clean(string(k))
}

// detail is what else is known of a row.
func detail(r Activity) string {
	var out []string
	if t := r.Trading; t != nil {
		out = append(out, fmt.Sprintf("price P&L %s, funding %s, fees %s", signed(t.PricePnL), signed(t.Funding), signed(t.Fee)))
		if !t.Other.IsZero() {
			out = append(out, "other "+signed(t.Other)+", which no listed move explains")
		}
	}
	if r.Purpose != "" {
		out = append(out, "for: "+clean(r.Purpose))
	}
	if r.TransferID != "" {
		out = append(out, "transfer "+clean(r.TransferID))
	}
	if len(r.PossibleMatches) > 0 {
		out = append(out, "other side may be "+clean(strings.Join(r.PossibleMatches, " or ")))
	}
	var chain, tx string
	for _, m := range r.Movements {
		chain, tx = cmp.Or(chain, m.Chain), cmp.Or(tx, m.TxID)
	}
	if chain != "" {
		out = append(out, "network "+clean(chain))
	}
	if tx != "" {
		out = append(out, "tx "+clean(tx))
	}
	return strings.Join(out, "; ")
}

const walletsPurposeDescription = `Say what a move of money was for, so that it can be traced later. ID is the ID
of a row of wallets history; a withdrawal joined to its deposit keeps it on
both. It is one line of 200 characters at most, and -clear removes it.
`

// purposeRequest is the body of PUT /v1/wallets/activity/{id}/purpose.
type purposeRequest struct {
	Purpose string `json:"purpose"`
}

func (a *app) walletsPurpose(ctx context.Context, args []string) error {
	var remove bool
	fs := a.flags("wallets purpose", "gembo wallets purpose ID TEXT, or ID -clear", walletsPurposeDescription)
	fs.BoolVar(&remove, "clear", false, "remove what was said")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	if len(rest) == 0 || strings.TrimSpace(rest[0]) == "" {
		return usagef("wallets purpose needs the ID of a move (see wallets history)")
	}
	purpose := strings.TrimSpace(strings.Join(rest[1:], " "))
	switch {
	case remove && len(rest) > 1:
		return usagef("wallets purpose -clear takes the ID alone")
	case !remove && purpose == "":
		return usagef("say what the move was for, or give -clear")
	}
	path := activityPath + "/" + url.PathEscape(strings.TrimSpace(rest[0])) + "/purpose"
	raw, err := a.call(ctx, http.MethodPut, path, nil, purposeRequest{Purpose: purpose})
	if err != nil {
		return fmt.Errorf("set the purpose: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var row Activity
	if err := json.Unmarshal(raw, &row); err != nil {
		return fmt.Errorf("read the move: %w", err)
	}
	said := "is for: " + clean(row.Purpose)
	if row.Purpose == "" {
		said = "has no purpose now"
	}
	a.printf("On %s, the %s of %s %s at %s %s\n", a.target, clean(string(row.Kind)), row.Amount, clean(row.Coin), ts(row.At), said)
	return nil
}

func oneCoin(command string, rest []string) (url.Values, error) {
	switch len(rest) {
	case 0:
		return nil, nil
	case 1:
		return url.Values{"coin": {rest[0]}}, nil
	}
	return nil, usagef("%s takes one coin, or none for every one", command)
}

func (a *app) walletsNetworks(ctx context.Context, args []string) error {
	fs := a.flags("wallets networks", "gembo wallets networks [COIN]", "Show every route of USDT and USDC, or of one of them, between Binance, Bybit and\nOKX: whether it is open, or why not, what the sending venue charges and the\nsmallest amount both take. Only a network that Gembo has verified, by its name and\nits token contract at both venues, is a route; the others are listed below. The\ncheapest open route of each pair of venues is marked. Gembo sends nothing.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	q, err := oneCoin("wallets networks", rest)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/wallets/networks", q, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var n Networks
	if err := json.Unmarshal(raw, &n); err != nil {
		return fmt.Errorf("read networks: %w", err)
	}
	var out bytes.Buffer
	renderNetworks(&out, n)
	a.write(out.Bytes())
	return nil
}

func renderNetworks(out *bytes.Buffer, n Networks) {
	tw := newTable(out)
	tw.row("COIN\tFROM\tTO\tNETWORK\tOPEN\tFEE\tMINIMUM\tNOTE")
	for _, r := range n.Routes {
		fee := figureOr(r.Fee, "unknown")
		if r.FeeRate.Valid && r.FeeRate.Decimal.IsPositive() {
			fee += " + " + fractionPct(r.FeeRate.Decimal)
		}
		note := strings.Join(r.Reasons, "; ")
		if r.Chosen {
			note = "cheapest"
		} else if note == "" {
			note = r.Note
		}
		if r.NeedsTag {
			note = strings.TrimPrefix(note+"; needs a tag", "; ")
		}
		tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(r.Coin), clean(r.From), clean(r.To), clean(r.NetworkName), yesNo(r.Open), fee, figureOr(r.Min, "unknown"), orDash(note))
	}
	tw.flush()
	for _, v := range n.Venues {
		if v.ReadAt == nil {
			fmt.Fprintf(out, "%s: its networks have not been read, so no route of it is known\n", clean(v.ExchangeID))
			continue
		}
		var unknown []string
		for _, w := range v.Networks {
			if w.Unknown != "" {
				unknown = append(unknown, clean(w.Coin)+" on "+clean(w.Chain))
			}
		}
		fmt.Fprintf(out, "%s: read at %s", clean(v.ExchangeID), ts(*v.ReadAt))
		if len(unknown) > 0 {
			fmt.Fprintf(out, "; not verified, so no route: %s", strings.Join(unknown, ", "))
		}
		fmt.Fprintln(out)
	}
}

func (a *app) walletsAddresses(ctx context.Context, args []string) error {
	fs := a.flags("wallets addresses", "gembo wallets addresses [COIN]", "Show the deposit addresses of each account, as its venue states them, with the\nnetwork Gembo has verified each to be on. A coin sent over another network than\nthe address's is lost: use none that says NOT VERIFIED. Check an address on the\nvenue's own site before you send to it.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	q, err := oneCoin("wallets addresses", rest)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/wallets/addresses", q, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var accounts []AccountAddresses
	if err := json.Unmarshal(raw, &accounts); err != nil {
		return fmt.Errorf("read addresses: %w", err)
	}
	var out bytes.Buffer
	tw := newTable(&out)
	tw.row("ACCOUNT\tCOIN\tNETWORK\tADDRESS\tTAG\tVENUE'S NAME")
	var notes []string
	for _, acc := range accounts {
		name := accountName(acc.ExchangeID, acc.Label, acc.VenueUID)
		for _, d := range acc.Addresses {
			network := clean(d.NetworkName)
			if d.Unknown != "" {
				network = "NOT VERIFIED: " + clean(d.Unknown)
			}
			tw.row("%s\t%s\t%s\t%s\t%s\t%s", name, clean(d.Coin), network, clean(d.Address), orDash(d.Tag), clean(d.Chain))
		}
		switch {
		case acc.Problem != "":
			notes = append(notes, name+": the last read failed: "+clean(acc.Problem))
		case acc.ReadAt == nil:
			notes = append(notes, name+": not read yet")
		case len(acc.Addresses) == 0:
			notes = append(notes, name+": the venue lists none")
		}
	}
	tw.flush()
	for _, n := range notes {
		fmt.Fprintln(&out, n)
	}
	a.write(out.Bytes())
	return nil
}
