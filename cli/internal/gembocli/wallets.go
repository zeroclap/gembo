package gembocli

import (
	"bytes"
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
  gembo wallets history [flags]        deposits, withdrawals and transfers, and which periods were read
  gembo wallets networks [COIN]        the routes of a coin between venues: open or why not, fee, minimum
  gembo wallets addresses [COIN]       each account's deposit addresses, by verified network
`

func (a *app) wallets(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "history":
			return a.walletsHistory(ctx, args[1:])
		case "networks":
			return a.walletsNetworks(ctx, args[1:])
		case "addresses":
			return a.walletsAddresses(ctx, args[1:])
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

const walletsHistoryDescription = `List what moved into, out of and around the accounts, as the venues list it,
newest first: deposits, withdrawals, transfers between an account's own wallets
("wallet") and to or from another account at the venue ("account"). Whoever made
the move, it is here: Gembo makes none.

Below the list it says which periods were read of each account and kind. A
movement outside them is not known, and a gap between two periods is shown.
`

func (a *app) walletsHistory(ctx context.Context, args []string) error {
	var account, kind, coin, from, to string
	var limit int
	fs := a.flags("wallets history", "gembo wallets history [-account ID] [-kind K] [-coin C] [-from DAY] [-to DAY] [-limit N]", walletsHistoryDescription)
	fs.StringVar(&account, "account", "", "one account's ID (see accounts list)")
	fs.StringVar(&kind, "kind", "", "deposit, withdrawal, wallet or account")
	fs.StringVar(&coin, "coin", "", "one coin")
	fs.StringVar(&from, "from", "", "from this UTC day, like 2026-12-01")
	fs.StringVar(&to, "to", "", "to this UTC day, inclusive")
	fs.IntVar(&limit, "limit", 0, "how many at most (default 100, at most 1000)")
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
	raw, err := a.call(ctx, http.MethodGet, "/v1/wallets/movements", q, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var m Movements
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("read movements: %w", err)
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
	renderMovements(&out, m, func(id string) string {
		if n := names[id]; n != "" {
			return n
		}
		return clean(id)
	})
	a.write(out.Bytes())
	return nil
}

func renderMovements(out *bytes.Buffer, m Movements, name func(string) string) {
	if len(m.Movements) == 0 {
		fmt.Fprintln(out, "No movement is stored for what was asked. What was read:")
	} else {
		tw := newTable(out)
		tw.row("TIME\tACCOUNT\tKIND\tAMOUNT\tCOIN\tFROM\tTO\tFEE\tNETWORK\tSTATUS\tTX")
		for _, v := range m.Movements {
			fee := "not stated"
			if v.Fee.Valid {
				fee = v.Fee.Decimal.String() + " " + clean(v.FeeCoin)
			}
			tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", ts(v.At), name(v.AccountID), clean(v.Kind), v.Amount, clean(v.Coin),
				orDash(v.FromWallet), orDash(v.ToWallet), strings.TrimSpace(fee), orDash(v.Chain), clean(v.Status), orDash(v.TxID))
		}
		tw.flush()
		if m.More {
			fmt.Fprintln(out, "There are older ones: raise -limit, or narrow with -from and -to.")
		}
		fmt.Fprintln(out, "\nWhat was read:")
	}
	for _, c := range m.Coverage {
		periods := make([]string, 0, len(c.Spans))
		for _, s := range c.Spans {
			periods = append(periods, ts(s.From)+" to "+ts(s.To))
		}
		text := strings.Join(periods, ", then NOT READ until ")
		if text == "" {
			text = "NOTHING READ"
		}
		if c.Problem != "" {
			text += " (last read failed: " + clean(c.Problem) + ")"
		}
		fmt.Fprintf(out, "  %s, %s: %s\n", name(c.AccountID), clean(c.Kind), text)
	}
}

// oneCoin reads the optional coin argument into a query.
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
