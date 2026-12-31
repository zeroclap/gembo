package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Moves that Gembo sends between wallets and between accounts of one venue
// (issue #384). The API plans and records what the operator confirms; its
// wallet-manager alone sends, and checks everything again first.

const (
	movesPath      = "/v1/moves"
	moveLimitsPath = "/v1/move-limits"
)

// moveRequest is the body of POST /v1/moves.
type moveRequest struct {
	transferRequest
	Digest string `json:"digest"`
}

// continueRequest is the body of POST /v1/moves/{id}/continue.
type continueRequest struct {
	Digest string `json:"digest"`
}

// resolveRequest is the body of POST /v1/moves/{id}/resolve.
type resolveRequest struct {
	Step int  `json:"step"`
	Sent bool `json:"sent"`
}

// moveWaitDefault is how long -wait waits: as long as a confirmation lasts.
const moveWaitDefault = 15 * time.Minute

const walletsMoveDescription = `Have Gembo move a coin between wallets, or between accounts, of one venue
(Binance, Bybit or OKX). It shows every call it would make, with the account
whose transfer key makes each, what the move is held to and the balances
afterwards; it sends only once you confirm. Gembo moves nothing out of a venue.

A move is sent only when the server's transfer guard is on, your user may move
money, you have limits for the coin (wallets limits), and each account that sends
has a transfer key (accounts transfer-keys add). What keeps a move from being
sent is shown, and the command exits 1.

A confirmation lasts 15 minutes. A move that stopped half way says where the
money is and is continued with transfers continue. -wait follows it until it has
arrived or stopped, and exits 1 if it did not arrive.

With -json the plan is printed and nothing is sent, unless -yes is given.
`

func (a *app) walletsMove(ctx context.Context, args []string) error {
	var from, to, coin, amount, purpose, origin string
	var yes, waitFor bool
	var timeout time.Duration
	fs := a.flags("wallets move", "gembo wallets move -from ACCOUNT -to ACCOUNT -coin C -amount N [-purpose TEXT] [-origin O] [-yes] [-wait]", walletsMoveDescription)
	fs.StringVar(&from, "from", "", "the account it leaves: ID, or ID:WALLET")
	fs.StringVar(&to, "to", "", "the account it goes to: ID, or ID:WALLET")
	fs.StringVar(&coin, "coin", "", "the coin, like USDT")
	fs.StringVar(&amount, "amount", "", "how much")
	fs.StringVar(&purpose, "purpose", "", "what the money is for, one line")
	fs.StringVar(&origin, "origin", "", "planned (default), rebalancing or arbitrage")
	fs.BoolVar(&yes, "yes", false, "send without asking")
	fs.BoolVar(&waitFor, "wait", false, "wait until it has arrived or stopped")
	fs.DurationVar(&timeout, "wait-timeout", moveWaitDefault, "how long -wait waits")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("wallets move takes flags only, not %q", rest[0])
	}
	for flag, value := range map[string]string{"-from": from, "-to": to, "-coin": coin, "-amount": amount} {
		if value == "" {
			return usagef("wallets move needs -from, -to, -coin and -amount; %s is missing", flag)
		}
	}
	if d, err := decimal.NewFromString(amount); err != nil || !d.IsPositive() {
		return usagef("-amount must be a number above zero, not %q", amount)
	}
	if timeout <= 0 {
		return usagef("-wait-timeout must be more than 0, not %s", timeout)
	}
	fromAccount, fromWallet := end(from)
	toAccount, toWallet := end(to)
	q := url.Values{"from": {fromAccount}, "to": {toAccount}, "coin": {coin}, "amount": {amount}}
	for name, value := range map[string]string{"from_wallet": fromWallet, "to_wallet": toWallet} {
		if value != "" {
			q.Set(name, value)
		}
	}
	raw, err := a.call(ctx, http.MethodGet, movesPath+"/plan", q, nil)
	if err != nil {
		return err
	}
	var plan MovePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return fmt.Errorf("read the plan: %w", err)
	}
	if a.asJSON {
		// -json has no room for a question, so without -yes only the plan is shown.
		if !yes || !plan.Possible {
			if err := a.emit(raw); err != nil {
				return err
			}
			if !plan.Possible {
				a.eprintf("gembo: the move cannot be sent\n")
				return errReported
			}
			return nil
		}
	} else {
		var out bytes.Buffer
		renderMovePlan(&out, plan)
		a.write(out.Bytes())
		if !plan.Possible {
			a.eprintf("gembo: the move cannot be sent\n")
			return errReported
		}
	}
	if !yes {
		question := fmt.Sprintf("\nSend %s %s from %s to %s on %s?", plan.Amount, clean(plan.Coin), clean(plan.From.Name), clean(plan.To.Name), a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}
	raw, err = a.call(ctx, http.MethodPost, movesPath, nil, moveRequest{
		transferRequest: transferRequest{From: fromAccount, FromWallet: fromWallet, To: toAccount, ToWallet: toWallet, Coin: coin,
			Amount: amount, Origin: origin, Purpose: purpose},
		Digest: plan.Digest,
	})
	if err != nil {
		return fmt.Errorf("send the move: %w", err)
	}
	return a.sentMove(ctx, raw, "Confirmed. The server sends it", waitFor, timeout)
}

func renderMovePlan(out *bytes.Buffer, p MovePlan) {
	fmt.Fprintf(out, "Move %s %s from %s to %s\n", p.Amount, clean(p.Coin), orDash(p.From.Name), orDash(p.To.Name))
	if len(p.Calls) > 0 {
		fmt.Fprintln(out, "\nGembo would make these calls:")
		renderCalls(out, p.Calls, p.Coin, false)
	}
	if p.Caps != nil {
		e, u := p.Caps.Effective, p.Caps.Used
		fmt.Fprintf(out, "\nLimits of %s: %s a move, %s a day (%s used), %s a day to this account (%s used), %s on the way (%s now).\n",
			clean(p.Coin), e.PerTransfer, e.PerDay, u.Day, e.PerDestinationPerDay, u.DestinationDay, e.InTransit, u.InTransit)
	}
	renderHoldings(out, p.After)
	if len(p.Blockers) > 0 {
		fmt.Fprintln(out, "\nIt cannot be sent:")
		for _, b := range p.Blockers {
			fmt.Fprintf(out, "  %s\n", clean(b))
		}
	}
	if len(p.Warnings) > 0 {
		fmt.Fprintln(out, "\nNote:")
		for _, w := range p.Warnings {
			fmt.Fprintf(out, "  %s\n", clean(w))
		}
	}
}

// walletName is a wallet in a sentence, "" being whichever the venue takes it from.
func walletName(account, wallet string) string {
	if wallet == "" {
		return orDash(account)
	}
	return orDash(account) + " " + clean(wallet)
}

func renderCalls(out *bytes.Buffer, calls []MoveCall, coin string, followed bool) {
	for _, c := range calls {
		state := ""
		if followed {
			state = " [" + strings.ReplaceAll(clean(c.State), "_", " ")
			if c.Reason != "" {
				state += ": " + strings.ReplaceAll(clean(c.Reason), "_", " ")
			}
			if c.Proof == "operator" {
				state += ", on your word"
			}
			state += "]"
		}
		key := "no transfer key"
		if c.KeyTitle != "" {
			key = fmt.Sprintf("the transfer key %q of %s", clean(c.KeyTitle), orDash(c.KeyName))
		}
		fmt.Fprintf(out, "  %d. %s %s from %s to %s, with %s%s\n", c.N, c.Amount, clean(coin), walletName(c.FromName, c.FromWallet),
			walletName(c.ToName, c.ToWallet), key, state)
	}
}

// sentMove prints a move that was confirmed, and with -wait follows it.
func (a *app) sentMove(ctx context.Context, raw json.RawMessage, first string, waitFor bool, timeout time.Duration) error {
	if !waitFor {
		if err := a.printTransfer(raw, first); err != nil {
			return err
		}
		if !a.asJSON {
			var t TransferView
			if err := json.Unmarshal(raw, &t); err != nil {
				return fmt.Errorf("read the transfer: %w", err)
			}
			a.printf("\nFollow it: %s\n", a.command("transfers show "+clean(t.ID)))
		}
		return nil
	}
	var t TransferView
	if err := json.Unmarshal(raw, &t); err != nil {
		return fmt.Errorf("read the transfer: %w", err)
	}
	a.eprintf("Waiting for %s on %s\n", clean(t.ID), a.target)
	raw, t, why := a.awaitMove(ctx, raw, t, timeout)
	if err := a.printTransfer(raw, ""); err != nil {
		return err
	}
	if why != "" {
		a.eprintf("gembo: the move has not arrived: %s\n", why)
		return errReported
	}
	return nil
}

// awaitMove reads a move until it arrived or nothing more of it is sent, and
// says why it did not arrive.
func (a *app) awaitMove(ctx context.Context, raw json.RawMessage, t TransferView, timeout time.Duration) (json.RawMessage, TransferView, string) {
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for {
		if t.Send != nil {
			switch t.Send.State {
			case SendDone:
				return raw, t, ""
			case SendCancelled:
				return raw, t, "it was cancelled"
			case SendStopped:
				// A step still on its way may yet arrive and finish it.
				if !inFlight(t) {
					return raw, t, "it stopped: " + strings.ReplaceAll(clean(t.Send.Reason), "_", " ")
				}
			}
		}
		// Nothing but the operator says what became of a call that is not known.
		if i := slices.IndexFunc(t.Calls, func(c MoveCall) bool { return c.State == SendUnknown }); i >= 0 {
			return raw, t, fmt.Sprintf("whether call %d was made is not known: look at the venue, then %s", t.Calls[i].N,
				a.command("transfers resolve "+clean(t.ID)))
		}
		select {
		case <-limited.Done():
			why := fmt.Sprintf("still under way after %s", timeout)
			if ctx.Err() != nil {
				why = "stopped waiting; the server goes on"
			}
			if t.Send != nil && t.Send.Reason != "" {
				why += "; it waits: " + strings.ReplaceAll(clean(t.Send.Reason), "_", " ")
			}
			if last != nil {
				why += fmt.Sprintf("; the last read failed: %v", last)
			}
			return raw, t, why
		case <-time.After(pollEvery):
		}
		next, err := a.call(limited, http.MethodGet, transfersPath+"/"+url.PathEscape(t.ID), nil, nil)
		if err == nil {
			var read TransferView
			if err = json.Unmarshal(next, &read); err == nil {
				raw, t, last = next, read, nil
				continue
			}
		}
		if limited.Err() == nil {
			last = err
			if !passingFailure(err) {
				return raw, t, err.Error()
			}
		}
	}
}

func inFlight(t TransferView) bool {
	return slices.ContainsFunc(t.Calls, func(c MoveCall) bool {
		return c.State == SendSubmitting || c.State == SendSubmitted
	})
}

func (a *app) transfersContinue(ctx context.Context, args []string) error {
	var yes, waitFor bool
	var timeout time.Duration
	fs := a.flags("transfers continue", "gembo transfers continue [-yes] [-wait] ID",
		"Confirm again a move Gembo sends that stopped, or whose confirmation ran out.\nIt shows where the money is and the calls still to be made, and sends them once\nyou confirm. Nothing that may still be on its way is sent again: resolve it\nfirst (transfers resolve).\n")
	fs.BoolVar(&yes, "yes", false, "do not ask")
	fs.BoolVar(&waitFor, "wait", false, "wait until it has arrived or stopped")
	fs.DurationVar(&timeout, "wait-timeout", moveWaitDefault, "how long -wait waits")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	path, err := transferID("transfers continue", rest)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		return usagef("-wait-timeout must be more than 0, not %s", timeout)
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	var t TransferView
	if err := json.Unmarshal(raw, &t); err != nil {
		return fmt.Errorf("read the transfer: %w", err)
	}
	if t.Send == nil {
		return usagef("Gembo does not send transfer %s", clean(t.ID))
	}
	if !a.asJSON {
		var out bytes.Buffer
		renderTransfer(&out, t, a.command)
		a.write(out.Bytes())
	}
	if !yes {
		if err := a.confirm(fmt.Sprintf("\nSend what is left of %s %s on %s?", t.Amount, clean(t.Coin), a.target)); err != nil {
			return err
		}
	}
	id := strings.TrimSpace(rest[0])
	raw, err = a.call(ctx, http.MethodPost, movesPath+"/"+url.PathEscape(id)+"/continue", nil, continueRequest{Digest: t.Digest})
	if err != nil {
		return fmt.Errorf("continue the move: %w", err)
	}
	return a.sentMove(ctx, raw, "Confirmed. The server sends what is left", waitFor, timeout)
}

func (a *app) transfersStop(ctx context.Context, args []string) error {
	fs := a.flags("transfers stop", "gembo transfers stop ID",
		"Send nothing more of a move Gembo sends. A call already made is not undone: it\nis followed until the venue says what became of it. Confirm it again with\ntransfers continue.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneArgument("transfers stop", rest)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodPost, movesPath+"/"+url.PathEscape(id)+"/stop", nil, nil)
	if err != nil {
		return fmt.Errorf("stop the move: %w", err)
	}
	return a.printTransfer(raw, "Stopped: nothing more of it is sent")
}

// oneArgument is the one ID a command about a move takes.
func oneArgument(command string, rest []string) (string, error) {
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return "", usagef("%s needs the ID of one transfer (see transfers list)", command)
	}
	return strings.TrimSpace(rest[0]), nil
}

func (a *app) transfersResolve(ctx context.Context, args []string) error {
	var step int
	var sent, notSent, yes bool
	fs := a.flags("transfers resolve", "gembo transfers resolve ID -step N -sent|-not-sent [-yes]",
		"Say what became of a call whose outcome is not known, after looking at the\nvenue: -sent that the money arrived, -not-sent that the call was never made. A\ncall said not to have been made is planned again and waits for you to confirm\nit (transfers continue). Saying -not-sent of a call that was made moves the\nmoney twice.\n")
	fs.IntVar(&step, "step", 0, "the number of the call (see transfers show)")
	fs.BoolVar(&sent, "sent", false, "the venue shows that it arrived")
	fs.BoolVar(&notSent, "not-sent", false, "the venue shows no such move")
	fs.BoolVar(&yes, "yes", false, "do not ask")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneArgument("transfers resolve", rest)
	if err != nil {
		return err
	}
	switch {
	case step < 1:
		return usagef("-step is required")
	case sent == notSent:
		return usagef("say one of -sent or -not-sent")
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	if _, err := a.api(); err != nil {
		return err
	}
	if !yes {
		question := fmt.Sprintf("Record on %s that call %d of %s was NOT made? If it was, the money is moved twice.", a.target, step, clean(id))
		if sent {
			question = fmt.Sprintf("Record on %s that call %d of %s arrived?", a.target, step, clean(id))
		}
		if err := a.confirm(question); err != nil {
			return err
		}
	}
	raw, err := a.call(ctx, http.MethodPost, movesPath+"/"+url.PathEscape(id)+"/resolve", nil, resolveRequest{Step: step, Sent: sent})
	if err != nil {
		return fmt.Errorf("resolve the step: %w", err)
	}
	return a.printTransfer(raw, "Recorded on your word")
}

// limits are what the user's moves are held to.

const walletsLimitsUsage = `Usage:
  gembo wallets limits                                 your limits, the server's ceilings, and whether it sends
  gembo wallets limits set -coin C -per-move N -per-day N -per-account-day N -in-transit N
                                                       set your limits of a coin; all four are needed
  gembo wallets limits clear -coin C                   remove them: none of the coin is then moved
`

func (a *app) walletsLimits(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "set":
			return a.walletsLimitsSet(ctx, args[1:])
		case "clear":
			return a.walletsLimitsClear(ctx, args[1:])
		}
	}
	fs := a.flags("wallets limits", "gembo wallets limits", "Show what your moves are held to: your limits of each coin, the server's own\nceiling, the lower of the two that holds, what was used today, and whether the\nserver sends moves at all. A coin without all four figures is not moved.\n\n"+walletsLimitsUsage)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("unknown wallets limits subcommand %q\n\n%s", rest[0], walletsLimitsUsage)
	}
	raw, err := a.call(ctx, http.MethodGet, moveLimitsPath, nil, nil)
	if err != nil {
		return err
	}
	return a.printLimits(raw, "")
}

func (a *app) printLimits(raw json.RawMessage, first string) error {
	if a.asJSON {
		return a.emit(raw)
	}
	var l MoveLimits
	if err := json.Unmarshal(raw, &l); err != nil {
		return fmt.Errorf("read limits: %w", err)
	}
	var out bytes.Buffer
	if first != "" {
		fmt.Fprintf(&out, "%s (%s)\n\n", first, clean(a.target.String()))
	}
	renderLimits(&out, l)
	a.write(out.Bytes())
	return nil
}

func capsText(c *TransferCaps) string {
	if c == nil {
		return "-"
	}
	return fmt.Sprintf("%s / %s / %s / %s", c.PerTransfer, c.PerDay, c.PerDestinationPerDay, c.InTransit)
}

func renderLimits(out *bytes.Buffer, l MoveLimits) {
	switch {
	case !l.CanMoveFunds:
		fmt.Fprintln(out, "Your user may not move money.")
	case l.PausedAt != nil:
		fmt.Fprintf(out, "Your moves are paused since %s (%s).\n", tsPtr(l.PausedAt), "gembo wallets resume")
	}
	switch {
	case !l.Sending.On:
		fmt.Fprintf(out, "The server sends nothing: %s.\n", clean(l.Sending.Problem))
	case l.Sending.Mode == "dry_run":
		fmt.Fprintln(out, "The server is in dry run: moves are checked and not sent.")
	default:
		fmt.Fprintln(out, "The server sends moves inside a venue.")
	}
	if len(l.Coins) == 0 {
		fmt.Fprintln(out, "\nNo coin has limits or a ceiling.")
		return
	}
	fmt.Fprintln(out, "\nPer move / per day / per account per day / on the way:")
	tw := newTable(out)
	tw.row("  COIN\tYOURS\tSERVER'S\tHOLDS\tUSED TODAY\tON THE WAY\tNOTE")
	for _, c := range l.Coins {
		var yours *TransferCaps
		if c.Limits != nil {
			yours = &TransferCaps{PerTransfer: c.Limits.PerTransfer, PerDay: c.Limits.PerDay,
				PerDestinationPerDay: c.Limits.PerDestinationPerDay, InTransit: c.Limits.InTransit}
		}
		tw.row("  %s\t%s\t%s\t%s\t%s\t%s\t%s", clean(c.Coin), capsText(yours), capsText(c.Ceiling), capsText(c.Effective),
			c.UsedToday, c.InTransit, orDash(c.Problem))
	}
	tw.flush()
}

func (a *app) walletsLimitsSet(ctx context.Context, args []string) error {
	var coin, perMove, perDay, perAccount, inTransit string
	fs := a.flags("wallets limits set", "gembo wallets limits set -coin C -per-move N -per-day N -per-account-day N -in-transit N",
		"Set what your moves of a coin are held to. All four are needed, and the server's\nceiling still holds: the lower of the two counts. A day is the UTC day, and a\nmove whose outcome is not known counts as made.\n\n"+walletsLimitsUsage)
	fs.StringVar(&coin, "coin", "", "the coin, like USDT")
	fs.StringVar(&perMove, "per-move", "", "the most of one move")
	fs.StringVar(&perDay, "per-day", "", "the most in a day")
	fs.StringVar(&perAccount, "per-account-day", "", "the most to one account in a day")
	fs.StringVar(&inTransit, "in-transit", "", "the most on its way at once")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("wallets limits set takes flags only, not %q", rest[0])
	}
	if coin == "" {
		return usagef("-coin is required")
	}
	for flag, value := range map[string]string{"-per-move": perMove, "-per-day": perDay, "-per-account-day": perAccount, "-in-transit": inTransit} {
		if d, err := decimal.NewFromString(value); err != nil || !d.IsPositive() {
			return usagef("%s must be a number above zero, not %q", flag, value)
		}
	}
	raw, err := a.call(ctx, http.MethodPut, moveLimitsPath+"/"+url.PathEscape(strings.TrimSpace(coin)), nil, map[string]string{
		"per_transfer": perMove, "per_day": perDay, "per_destination_per_day": perAccount, "in_transit": inTransit,
	})
	if err != nil {
		return fmt.Errorf("set the limits: %w", err)
	}
	return a.printLimits(raw, "Set")
}

func (a *app) walletsLimitsClear(ctx context.Context, args []string) error {
	var coin string
	fs := a.flags("wallets limits clear", "gembo wallets limits clear -coin C", "Remove your limits of a coin, after which none of it is moved.\n")
	fs.StringVar(&coin, "coin", "", "the coin, like USDT")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 || coin == "" {
		return usagef("wallets limits clear takes -coin")
	}
	raw, err := a.call(ctx, http.MethodDelete, moveLimitsPath+"/"+url.PathEscape(strings.TrimSpace(coin)), nil, nil)
	if err != nil {
		return fmt.Errorf("remove the limits: %w", err)
	}
	return a.printLimits(raw, "Removed")
}

func (a *app) walletsPause(ctx context.Context, args []string, resume bool) error {
	name, method, done := "wallets pause", http.MethodPost, "Paused: nothing more of your moves is sent"
	description := "Send nothing more of your moves until wallets resume. A call already made is not\nundone. It holds your moves alone; the server's kill switch holds everyone's.\n"
	if resume {
		name, method, done = "wallets resume", http.MethodDelete, "Resumed"
		description = "Let your moves be sent again. A move whose confirmation ran out while paused\nneeds confirming again (transfers continue).\n"
	}
	fs := a.flags(name, "gembo "+name, description)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("%s takes no arguments, not %q", name, rest[0])
	}
	raw, err := a.call(ctx, method, movesPath+"/pause", nil, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimPrefix(name, "wallets "), err)
	}
	return a.printLimits(raw, done)
}

// transferKeyRequest is the body of POST /v1/account/transfer-keys.
type transferKeyRequest struct {
	AccountID  string `json:"account_id"`
	Title      string `json:"title"`
	APIKey     string `json:"api_key"`
	APISecret  string `json:"api_secret"`
	Passphrase string `json:"passphrase,omitempty"`
}

const transferKeysPath = "/v1/account/transfer-keys"

const transferKeysAddDescription = `Store the key that may move money of one account: a key of its own, apart from
the trading and read-only keys, that can move funds and can neither withdraw
nor, at Binance and Bybit, trade. Restrict it to the server's address at the
venue.

The API asks the venue about the key first, and refuses one that can withdraw,
that is of another account, or that another user has the account of. It seals
the key so that only the server's wallet-manager can open it again.

The key, the secret and, for OKX, the passphrase are asked for without echo, or
read from standard input with -secrets-stdin, one per line. They are never taken
from a flag or the environment.
`

func (a *app) transferKeysAdd(ctx context.Context, args []string) error {
	var account, title string
	var secretsStdin bool
	fs := a.flags("accounts transfer-keys add", "gembo accounts transfer-keys add -account ID -title T [-secrets-stdin]", transferKeysAddDescription)
	fs.StringVar(&account, "account", "", "the ID of the account (see accounts list) (required)")
	fs.StringVar(&title, "title", "", "a name for the key (required)")
	fs.BoolVar(&secretsStdin, "secrets-stdin", false, "read the key, the secret and for OKX the passphrase from standard input, one per line, instead of asking")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	account, title = strings.TrimSpace(account), strings.TrimSpace(title)
	switch {
	case len(rest) > 0:
		return usagef("accounts transfer-keys add takes flags only, not %q", rest[0])
	case account == "" || title == "":
		return usagef("-account and -title are required")
	case !secretsStdin && a.p.ReadPassword == nil:
		return usagef("standard input is not a terminal: pass -secrets-stdin")
	}
	// The exchange says which secrets are asked for.
	accounts, _, err := a.readAccounts(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(accounts, func(v VenueAccount) bool { return v.ID == account })
	if i < 0 {
		return fmt.Errorf("no account %s (see %s)", clean(account), a.command("accounts list"))
	}
	exchange := accounts[i].ExchangeID
	needsPassphrase, known := credentialExchanges[exchange]
	if !known {
		return fmt.Errorf("no transfer key is taken for %s", clean(exchange))
	}
	a.eprintf("Storing a key of %s that may move money on %s\n", accountName(exchange, accounts[i].Label, accounts[i].VenueUID), a.target)
	secrets := credentialRequest{ExchangeID: exchange}
	if err := a.readCredentialSecrets(&secrets, needsPassphrase, secretsStdin); err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodPost, transferKeysPath, nil, transferKeyRequest{
		AccountID: account, Title: title, APIKey: secrets.APIKey, APISecret: secrets.APISecret, Passphrase: secrets.Passphrase,
	})
	if err != nil {
		return fmt.Errorf("store the transfer key: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var k TransferKey
	if err := json.Unmarshal(raw, &k); err != nil {
		return fmt.Errorf("read the stored key: %w", err)
	}
	a.printf("Stored transfer key %s on %s: %s, key %s.\n", clean(k.ID), a.target, orDash(k.Title), orDash(k.APIKey))
	var out bytes.Buffer
	printKey(&out, "transfer key", k.ID, k.Title, &k.Check)
	a.write(out.Bytes())
	return nil
}

func (a *app) transferKeysRemove(ctx context.Context, args []string) error {
	var yes bool
	fs := a.flags("accounts transfer-keys remove", "gembo accounts transfer-keys remove [-yes] KEY_ID",
		"Forget a transfer key (its ID is in accounts list): no move is then sent with it.\nIt does nothing at the venue: revoke the key there.\n")
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return usagef("accounts transfer-keys remove takes one key ID")
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	if _, err := a.api(); err != nil {
		return err
	}
	if !yes {
		if err := a.confirm(fmt.Sprintf("Remove the transfer key %s from %s?", clean(rest[0]), a.target)); err != nil {
			return err
		}
	}
	if _, err := a.call(ctx, http.MethodDelete, transferKeysPath+"/"+url.PathEscape(rest[0]), nil, nil); err != nil {
		return fmt.Errorf("remove the transfer key: %w", err)
	}
	if a.asJSON {
		return a.emit(map[string]any{"key_id": rest[0], "removed": true})
	}
	a.printf("Removed transfer key %s from %s.\n", clean(rest[0]), a.target)
	return nil
}
