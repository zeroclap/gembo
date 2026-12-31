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

	"github.com/shopspring/decimal"
)

// Planning and following the moves of money between accounts (issues #382 and
// #384). Those made by hand are moved at the venue; those Gembo sends are in
// moves.go.

const transfersUsage = `Usage:
  gembo transfers plan -from ACCOUNT -to ACCOUNT -coin C -amount N
                                       how to make a move by hand: network, fee, steps, holdings after
  gembo transfers track -from ... -to ... -coin C -amount N
                                       follow a move you are making until it arrives
  gembo transfers list                 the moves that are followed (-all for every one)
  gembo transfers show ID              one move: its steps and the venues' records of it
  gembo transfers match ID RECORD...   say which record is the move's, when more than one fits
  gembo transfers confirm ID           say that it arrived, where no venue lists an arrival
  gembo transfers cancel ID            stop following it
Of a move that Gembo sends (wallets move):
  gembo transfers continue ID          confirm again what is left of a move that stopped
  gembo transfers stop ID              send nothing more of it
  gembo transfers resolve ID -step N -sent|-not-sent
                                       say what became of a call whose outcome is not known
ACCOUNT is the id of an account (gembo accounts list), or ID:WALLET with funding,
spot or trading. A move planned or tracked here is made by you, at the venue.
`

const (
	transfersPath = "/v1/transfers"
	rebalancePath = "/v1/rebalance"
)

// transferRequest is the body of POST /v1/transfers.
type transferRequest struct {
	From       string `json:"from"`
	FromWallet string `json:"from_wallet,omitempty"`
	To         string `json:"to"`
	ToWallet   string `json:"to_wallet,omitempty"`
	Coin       string `json:"coin"`
	Amount     string `json:"amount"`
	Network    string `json:"network,omitempty"`
	Origin     string `json:"origin,omitempty"`
	Purpose    string `json:"purpose,omitempty"`
}

// matchRequest is the body of POST /v1/transfers/{id}/match.
type matchRequest struct {
	MovementIDs []string `json:"movement_ids"`
}

func (a *app) transfers(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("%s", transfersUsage)
	}
	switch args[0] {
	case "plan":
		return a.transfersPlan(ctx, args[1:])
	case "track":
		return a.transfersTrack(ctx, args[1:])
	case "list":
		return a.transfersList(ctx, args[1:])
	case "show":
		return a.transfersShow(ctx, args[1:])
	case "match":
		return a.transfersMatch(ctx, args[1:])
	case "continue":
		return a.transfersContinue(ctx, args[1:])
	case "stop":
		return a.transfersStop(ctx, args[1:])
	case "resolve":
		return a.transfersResolve(ctx, args[1:])
	case "confirm":
		return a.transfersEnd(ctx, "confirm", "Say that a move arrived, on your word: for a venue that lists no record of an\narrival, such as a wallet's deposit to your main wallet. The move is then ended.\n", args[1:])
	case "cancel":
		return a.transfersEnd(ctx, "cancel", "Stop following a move. It changes nothing at any venue: money that was sent is\nstill on its way.\n", args[1:])
	}
	return usagef("unknown transfers subcommand %q\n\n%s", args[0], transfersUsage)
}

// moveFlags are what a plan and a tracked move are both told.
type moveFlags struct {
	from, to, coin, amount, network string
}

func (a *app) moveFlagSet(name, synopsis, description string, m *moveFlags, more func(add func(*string, string, string))) func([]string) error {
	fs := a.flags(name, synopsis, description)
	fs.StringVar(&m.from, "from", "", "the account it leaves: ID, or ID:WALLET")
	fs.StringVar(&m.to, "to", "", "the account it goes to: ID, or ID:WALLET")
	fs.StringVar(&m.coin, "coin", "", "the coin, like USDT")
	fs.StringVar(&m.amount, "amount", "", "what leaves the source account, the fee included")
	fs.StringVar(&m.network, "network", "", "the network to use (default the cheapest open one)")
	if more != nil {
		more(func(p *string, flag, usage string) { fs.StringVar(p, flag, "", usage) })
	}
	return func(args []string) error {
		rest, err := a.parse(fs, args)
		if err != nil {
			return err
		}
		if len(rest) > 0 {
			return usagef("%s takes flags only, not %q", name, rest[0])
		}
		for flag, value := range map[string]string{"-from": m.from, "-to": m.to, "-coin": m.coin, "-amount": m.amount} {
			if value == "" {
				return usagef("%s needs -from, -to, -coin and -amount; %s is missing", name, flag)
			}
		}
		if d, err := decimal.NewFromString(m.amount); err != nil || !d.IsPositive() {
			return usagef("-amount must be a number above zero, not %q", m.amount)
		}
		return nil
	}
}

// end splits ACCOUNT[:WALLET].
func end(s string) (account, wallet string) {
	account, wallet, _ = strings.Cut(s, ":")
	return strings.TrimSpace(account), strings.ToLower(strings.TrimSpace(wallet))
}

func (a *app) transfersPlan(ctx context.Context, args []string) error {
	var m moveFlags
	parse := a.moveFlagSet("transfers plan", "gembo transfers plan -from ACCOUNT -to ACCOUNT -coin C -amount N [-network N]",
		"Say how a move of money would be made by hand: the network, its fee, each step,\nand what every account holds after it against what its positions need. It moves\nnothing. A move that cannot be planned says why, and the command exits 1.\n\n"+transfersUsage, &m, nil)
	if err := parse(args); err != nil {
		return err
	}
	from, fromWallet := end(m.from)
	to, toWallet := end(m.to)
	q := url.Values{"from": {from}, "to": {to}, "coin": {m.coin}, "amount": {m.amount}}
	for name, value := range map[string]string{"from_wallet": fromWallet, "to_wallet": toWallet, "network": m.network} {
		if value != "" {
			q.Set(name, value)
		}
	}
	raw, err := a.call(ctx, http.MethodGet, transfersPath+"/plan", q, nil)
	if err != nil {
		return err
	}
	var plan Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return fmt.Errorf("read the plan: %w", err)
	}
	if a.asJSON {
		if err := a.emit(raw); err != nil {
			return err
		}
	} else {
		var out bytes.Buffer
		renderPlan(&out, plan)
		if plan.Possible {
			fmt.Fprintf(&out, "\nNothing was sent. To follow it once you make it: %s\n",
				a.command("transfers track "+strings.Join(trackArgs(m), " ")))
		}
		a.write(out.Bytes())
	}
	if !plan.Possible {
		a.eprintf("gembo: the move cannot be planned\n")
		return errReported
	}
	return nil
}

// trackArgs are the flags of the move planned, as transfers track takes them.
func trackArgs(m moveFlags) []string {
	out := []string{"-from", clean(m.from), "-to", clean(m.to), "-coin", clean(m.coin), "-amount", clean(m.amount)}
	if m.network != "" {
		out = append(out, "-network", clean(m.network))
	}
	return out
}

func renderPlan(out *bytes.Buffer, p Plan) {
	fmt.Fprintf(out, "Move %s %s from %s to %s\n", p.Amount, clean(p.Coin), orDash(p.From.Name), orDash(p.To.Name))
	if !p.Possible {
		fmt.Fprintln(out, "\nIt cannot be planned:")
		for _, b := range p.Blockers {
			fmt.Fprintf(out, "  %s\n", clean(b))
		}
	} else {
		if p.NetworkName != "" {
			fmt.Fprintf(out, "Network: %s\n", clean(p.NetworkName))
		}
		fmt.Fprintf(out, "Fee: %s. Arrives: %s.\n", figureOr(p.Fee, "not stated"), figureOr(p.Arrives, "not known"))
		fmt.Fprintln(out, "\nYou make these steps at the venues:")
		renderSteps(out, p.Steps, false)
	}
	renderHoldings(out, p.After)
	if len(p.Warnings) > 0 {
		fmt.Fprintln(out, "\nNote:")
		for _, w := range p.Warnings {
			fmt.Fprintf(out, "  %s\n", clean(w))
		}
	}
}

// renderHoldings is what each account holds before and after a move, against
// what it needs.
func renderHoldings(out *bytes.Buffer, after []AccountAfter) {
	if len(after) == 0 {
		return
	}
	fmt.Fprintln(out, "\nHoldings, over all wallets of each account:")
	tw := newTable(out)
	tw.row("  ACCOUNT\tHOLDS\tAFTER\tNEEDS\tON THE WAY\tSTATE")
	for _, x := range after {
		state := "ok"
		switch {
		case x.Short:
			state = "SHORT of what it needs"
		case !x.Need.Valid:
			state = "need not known"
		}
		if len(x.Notes) > 0 {
			state += ": " + cleanList(x.Notes)
		}
		tw.row("  %s\t%s\t%s\t%s\t%s\t%s", clean(x.Name), figureOr(x.Held, "unknown"), figureOr(x.After, "unknown"),
			figureOr(x.Need, "unknown"), x.InTransit, state)
	}
	tw.flush()
}

func renderSteps(out *bytes.Buffer, steps []TransferStep, followed bool) {
	for _, s := range steps {
		state := ""
		if followed && s.Followed {
			state = " [" + clean(s.Status) + "]"
		}
		fmt.Fprintf(out, "  %d. %s%s\n", s.N, clean(s.Instruction), state)
		if s.Address != "" {
			fmt.Fprintf(out, "       address %s", clean(s.Address))
			if s.Tag != "" {
				fmt.Fprintf(out, ", tag %s", clean(s.Tag))
			}
			fmt.Fprintln(out)
		}
		if s.Contract != "" {
			fmt.Fprintf(out, "       token contract %s\n", clean(s.Contract))
		}
	}
}

// renderSending says where the sending of a move Gembo sends is, and what the
// operator can do about it.
func renderSending(out *bytes.Buffer, t TransferView, command func(string) string) {
	s := t.Send
	fmt.Fprintf(out, "Gembo sends it: %s", clean(s.State))
	if s.Reason != "" {
		fmt.Fprintf(out, " (%s)", strings.ReplaceAll(clean(s.Reason), "_", " "))
	}
	if s.State == SendApproved && s.ApprovedUntil != nil {
		fmt.Fprintf(out, ", confirmed until %s", tsPtr(s.ApprovedUntil))
	}
	fmt.Fprintln(out)
	if i := slices.IndexFunc(t.Calls, func(c MoveCall) bool { return c.State == SendUnknown }); i >= 0 {
		fmt.Fprintf(out, "Whether call %d was made is not known. Look at the venue, then: %s\n", t.Calls[i].N,
			command(fmt.Sprintf("transfers resolve %s -step %d -sent|-not-sent", clean(t.ID), t.Calls[i].N)))
		return
	}
	if s.State == SendStopped && (t.Status == "waiting" || t.Status == "sent") {
		fmt.Fprintf(out, "Nothing more is sent until you say: %s\n", command("transfers continue "+clean(t.ID)))
	}
}

func (a *app) transfersTrack(ctx context.Context, args []string) error {
	var m moveFlags
	var purpose, origin string
	parse := a.moveFlagSet("transfers track", "gembo transfers track -from ACCOUNT -to ACCOUNT -coin C -amount N [-network N] [-purpose TEXT] [-origin O]",
		"Follow a move that you are making, or made a short while ago, until a venue\nshows that it arrived. It sends nothing: the money is yours to move. A record of\nup to 30 minutes before this is taken as this move's. A move nothing is seen of\nin 7 days is no longer followed.\n\n"+transfersUsage, &m,
		func(add func(*string, string, string)) {
			add(&purpose, "purpose", "what the money is for, one line")
			add(&origin, "origin", "planned (default), rebalancing or arbitrage")
		})
	if err := parse(args); err != nil {
		return err
	}
	from, fromWallet := end(m.from)
	to, toWallet := end(m.to)
	raw, err := a.call(ctx, http.MethodPost, transfersPath, nil, transferRequest{From: from, FromWallet: fromWallet, To: to, ToWallet: toWallet,
		Coin: m.coin, Amount: m.amount, Network: m.network, Origin: origin, Purpose: purpose})
	if err != nil {
		return fmt.Errorf("follow the move: %w", err)
	}
	return a.printTransfer(raw, "Following it. Nothing was sent: make the steps at the venues.")
}

// printTransfer renders one transfer as the API answered it.
func (a *app) printTransfer(raw json.RawMessage, first string) error {
	if a.asJSON {
		return a.emit(raw)
	}
	var t TransferView
	if err := json.Unmarshal(raw, &t); err != nil {
		return fmt.Errorf("read the transfer: %w", err)
	}
	var out bytes.Buffer
	if first != "" {
		fmt.Fprintf(&out, "%s (%s)\n\n", first, clean(a.target.String()))
	}
	renderTransfer(&out, t, a.command)
	a.write(out.Bytes())
	return nil
}

func renderTransfer(out *bytes.Buffer, t TransferView, command func(string) string) {
	fmt.Fprintf(out, "Transfer %s: %s %s from %s to %s\n", clean(t.ID), t.Amount, clean(t.Coin), clean(t.FromName), clean(t.ToName))
	status := clean(t.Status)
	if t.Proof == "operator" {
		status += " (on your word)"
	}
	fmt.Fprintf(out, "Status %s, %s, declared %s", status, clean(string(t.Origin)), ts(t.CreatedAt))
	if t.Purpose != "" {
		fmt.Fprintf(out, ", for: %s", clean(t.Purpose))
	}
	fmt.Fprintln(out)
	if t.Send != nil {
		renderSending(out, t, command)
	}
	fmt.Fprintf(out, "Fee: planned %s, actual %s. Arrives: planned %s, actual %s.\n", figureOr(t.PlannedFee, "not stated"),
		figureOr(t.ActualFee, "not known"), figureOr(t.PlannedArrives, "not known"), figureOr(t.Arrived, "not known"))
	switch {
	case t.CreditedAt != nil && t.SentAt != nil:
		fmt.Fprintf(out, "Sent %s, arrived %s.\n", tsPtr(t.SentAt), tsPtr(t.CreditedAt))
	case t.CreditedAt != nil:
		fmt.Fprintf(out, "Arrived %s.\n", tsPtr(t.CreditedAt))
	case t.SentAt != nil:
		fmt.Fprintf(out, "Sent %s, not yet seen to arrive.\n", tsPtr(t.SentAt))
	case t.Status == "waiting":
		fmt.Fprintf(out, "Nothing of it has been seen. It is followed until %s.\n", ts(t.ExpiresAt))
	}
	if t.Send != nil {
		fmt.Fprintln(out, "\nCalls:")
		renderCalls(out, t.Calls, t.Coin, true)
	} else {
		fmt.Fprintln(out, "\nSteps:")
		renderSteps(out, t.Steps, true)
	}
	for _, n := range t.Notes {
		fmt.Fprintf(out, "Note: %s\n", clean(n))
	}
	if len(t.Movements) == 0 {
		return
	}
	fmt.Fprintln(out, "\nThe venues' records:")
	tw := newTable(out)
	tw.row("  RECORD\tTIME\tKIND\tAMOUNT\tSTATUS\tSTEP\tTX")
	for _, m := range t.Movements {
		step := "could be it"
		for _, s := range t.Steps {
			if slices.Contains(s.MovementIDs, m.ID) {
				step = fmt.Sprint(s.N)
			}
		}
		tw.row("  %s\t%s\t%s %s\t%s %s\t%s\t%s\t%s", clean(m.ID), ts(m.At), clean(m.ExchangeID), clean(m.Kind), m.Amount, clean(m.Coin),
			clean(m.Status), step, orDash(m.TxID))
	}
	tw.flush()
	if len(t.Candidates) > 0 {
		fmt.Fprintf(out, "\nMore than one record fits, so none was taken. Say which: %s\n", command("transfers match "+clean(t.ID)+" RECORD"))
	}
}

func (a *app) transfersList(ctx context.Context, args []string) error {
	var all bool
	fs := a.flags("transfers list", "gembo transfers list [-all]", "List the moves that are followed, and those that ended in the last day. -all\nlists every one.\n")
	fs.BoolVar(&all, "all", false, "every one, however old")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("transfers list takes no arguments, not %q", rest[0])
	}
	var q url.Values
	if all {
		q = url.Values{"all": {"true"}}
	}
	raw, err := a.call(ctx, http.MethodGet, transfersPath, q, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var list []TransferView
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("read transfers: %w", err)
	}
	if len(list) == 0 {
		a.printf("no transfer is followed on %s\n", a.target)
		return nil
	}
	var out bytes.Buffer
	tw := newTable(&out)
	tw.row("ID\tDECLARED\tFROM\tTO\tAMOUNT\tCOIN\tSTATUS\tFEE\tFOR")
	for _, t := range list {
		status := clean(t.Status)
		if len(t.Candidates) > 0 {
			status += ", say which record"
		}
		tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(t.ID), ts(t.CreatedAt), clean(t.FromName), clean(t.ToName), t.Amount,
			clean(t.Coin), status, figureOr(t.ActualFee, "unknown"), orDash(t.Purpose))
	}
	tw.flush()
	a.write(out.Bytes())
	return nil
}

// transferID is the one argument of a command about one transfer.
func transferID(command string, rest []string) (string, error) {
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return "", usagef("%s needs the ID of one transfer (see transfers list)", command)
	}
	return transfersPath + "/" + url.PathEscape(strings.TrimSpace(rest[0])), nil
}

func (a *app) transfersShow(ctx context.Context, args []string) error {
	fs := a.flags("transfers show", "gembo transfers show ID", "Show one followed move: its steps, the fee and time planned and seen, and the\nvenues' records it was matched with or could be.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	path, err := transferID("transfers show", rest)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	return a.printTransfer(raw, "")
}

func (a *app) transfersEnd(ctx context.Context, verb, description string, args []string) error {
	name := "transfers " + verb
	fs := a.flags(name, "gembo "+name+" ID", description)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	path, err := transferID(name, rest)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodPost, path+"/"+verb, nil, nil)
	if err != nil {
		return fmt.Errorf("%s the transfer: %w", verb, err)
	}
	return a.printTransfer(raw, map[string]string{"confirm": "Confirmed", "cancel": "No longer followed"}[verb])
}

func (a *app) transfersMatch(ctx context.Context, args []string) error {
	fs := a.flags("transfers match", "gembo transfers match ID RECORD...", "Say which of the venues' records are a move's, when more than one fits it or\nnone was taken. RECORD is a record's ID, from transfers show or wallets history.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) < 2 {
		return usagef("transfers match needs the ID of a transfer and of one record or more")
	}
	path, err := transferID("transfers match", rest[:1])
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodPost, path+"/match", nil, matchRequest{MovementIDs: rest[1:]})
	if err != nil {
		return fmt.Errorf("match the records: %w", err)
	}
	return a.printTransfer(raw, "Matched")
}
