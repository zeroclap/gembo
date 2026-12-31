package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// How Gembo's P&L compares with what the venues' own ledgers say (issue #70).
// The API does the comparing, from the ledger rows position-manager stored; this
// only asks and prints.

// reconciledPart prints one comparison: Gembo's amount, the ledger's, and
// whether they agree.
func reconciledPart(p ReconcilePart) string {
	verdict := "ok"
	if !p.Within {
		verdict = "OFF"
	}
	return fmt.Sprintf("%s\t%s\t%s\t%s\t%s", p.Gembo, p.Ledger, p.Difference, p.Tolerance, verdict)
}

func verdictOf(s ReconcileStatus) string {
	switch s {
	case ReconcileMatches:
		return "matches"
	case ReconcileDiffers:
		return "DIFFERS"
	case ReconcileIncomplete:
		return "INCOMPLETE (no verdict can be given)"
	}
	return clean(string(s))
}

func (a *app) pnlReconcile(ctx context.Context, args []string) error {
	var entries bool
	fs := a.flags("pnl reconcile", "gembo pnl reconcile ID [-entries]", "Compare one position's P&L with what each venue's own ledger says: price P&L,\nfunding and fees per leg, and the net. A part that is off by more than the\ntolerance, or a ledger that was not read for the whole time the position was\nheld, is named; the command exits 1 unless the ledgers agree. It reads what\nposition-manager stored and asks no venue.\n")
	fs.BoolVar(&entries, "entries", false, "also list the ledger rows matched to the position")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID("pnl reconcile", rest)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, positionPath(id, "/reconciliation"), nil, nil)
	if err != nil {
		return err
	}
	var r PositionReconciliation
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("read reconciliation: %w", err)
	}
	if a.asJSON {
		if err := a.emit(raw); err != nil {
			return err
		}
	} else {
		var out bytes.Buffer
		renderPositionReconciliation(&out, r, entries)
		a.write(out.Bytes())
	}
	switch r.Status {
	case ReconcileMatches:
		return nil
	case ReconcileDiffers:
		a.eprintf("gembo: position %s differs from the venues' ledgers beyond the tolerance\n", clean(r.PositionID))
	default:
		a.eprintf("gembo: position %s cannot be compared with the venues' ledgers yet (%d issue(s))\n", clean(r.PositionID), len(r.Issues))
	}
	return errReported
}

func renderPositionReconciliation(out *bytes.Buffer, r PositionReconciliation, withEntries bool) {
	fmt.Fprintf(out, "Position %s against the venues' ledgers\n", clean(r.PositionID))
	fmt.Fprintf(out, "  symbol      %s, settled in %s\n", clean(r.Symbol), orDash(r.Currency))
	fmt.Fprintf(out, "  verdict     %s\n", verdictOf(r.Status))
	for _, issue := range r.Issues {
		fmt.Fprintf(out, "  issue       %s\n", clean(issue))
	}
	for _, note := range r.Notes {
		fmt.Fprintf(out, "  note        %s\n", clean(note))
	}

	fmt.Fprintln(out, "Amounts are in the settle currency and signed as they move the balance; a fee paid is negative.")
	tw := newTable(out)
	tw.row("  LEG\tEXCHANGE\tROWS\tPART\tGEMBO\tLEDGER\tDIFFERENCE\tTOLERANCE\t")
	for _, l := range r.Legs {
		for i, p := range l.Parts {
			leg, exchange, rows := "", "", ""
			if i == 0 {
				leg, exchange, rows = clean(l.Leg), orDash(l.ExchangeID), fmt.Sprint(l.Entries)
			}
			tw.row("  %s\t%s\t%s\t%s\t%s", leg, exchange, rows, clean(p.Part), reconciledPart(p))
		}
	}
	tw.row("  both\t\t\tnet\t%s", reconciledPart(r.Net))
	tw.flush()

	fmt.Fprintf(out, "Ledger rows matched to the position: %d", len(r.Entries))
	if withEntries {
		fmt.Fprintln(out)
		renderMatchedEntries(out, r.Entries)
	} else {
		fmt.Fprintln(out, " (-entries lists them)")
	}
	fmt.Fprintf(out, "Computed %s\n", ts(r.ComputedAt))
}

func renderMatchedEntries(out *bytes.Buffer, entries []MatchedEntry) {
	if len(entries) == 0 {
		return
	}
	tw := newTable(out)
	tw.row("  TIME\tLEG\tMATCHED BY\tTYPE\tCHANGE\tPRICE P&L\tFUNDING\tFEE\tCCY\tTRADE ID\tORDER ID")
	for _, e := range entries {
		tw.row("  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", ts(e.At), clean(e.Leg), clean(e.MatchedBy), orDash(e.Type),
			e.Change, dec(e.PricePnL), dec(e.Funding), dec(e.Fee), orDash(e.Currency), orDash(e.TradeID), orDash(e.OrderID))
	}
	tw.flush()
}

func (a *app) pnlEquity(ctx context.Context, args []string) error {
	var from, to string
	var entries bool
	fs := a.flags("pnl equity", "gembo pnl equity [-from DAY] [-to DAY] [-entries]", "Compare, for each account, how its equity changed over a period with the net\nP&L of Gembo's positions on it; what the ledger moved that no position owns (a\ntransfer, a fee of an order Gembo did not send) is shown and taken out, and\nwhat is left is unexplained. It also lists the positions closed in the period\nwhose P&L does not match their ledger. A day is like 2026-12-01, both ends\nincluded; with none the last 7 days up to today, which is as far back as a venue\nlists. It reads what position-manager stored and asks no venue. Exits 1 unless\neverything agrees and every comparison could be judged.\n")
	fs.StringVar(&from, "from", "", "the first UTC day, like 2026-12-01")
	fs.StringVar(&to, "to", "", "the last UTC day, like 2026-12-31")
	fs.BoolVar(&entries, "entries", false, "also list the ledger rows no position owns")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("pnl equity takes flags only, not %q", rest[0])
	}
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	for _, d := range []struct{ flag, day string }{{"from", from}, {"to", to}} {
		if _, err := time.Parse(time.DateOnly, d.day); d.day != "" && err != nil {
			return usagef("-%s %q is not a day like 2026-12-01", d.flag, d.day)
		}
	}
	if from != "" && to != "" && from > to {
		return usagef("-from %s is after -to %s", from, to)
	}
	query := url.Values{}
	if from != "" {
		query.Set("from", from)
	}
	if to != "" {
		query.Set("to", to)
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/pnl/reconciliation", query, nil)
	if err != nil {
		return err
	}
	var rep LedgerReconciliation
	if err := json.Unmarshal(raw, &rep); err != nil {
		return fmt.Errorf("read reconciliation: %w", err)
	}
	if a.asJSON {
		if err := a.emit(raw); err != nil {
			return err
		}
	} else {
		var out bytes.Buffer
		renderLedgerReconciliation(&out, rep, entries)
		a.write(out.Bytes())
	}

	failing := rep.Differing + rep.Incomplete
	for _, acc := range rep.Accounts {
		if acc.Status != ReconcileMatches {
			failing++
		}
	}
	if failing > 0 {
		a.eprintf("gembo: %d account(s) or position(s) do not agree with the venues' ledgers, or could not be judged\n", failing)
		return errReported
	}
	return nil
}

func renderLedgerReconciliation(out *bytes.Buffer, rep LedgerReconciliation, withEntries bool) {
	fmt.Fprintf(out, "Equity against P&L, from %s to %s (UTC days)\n", orDash(rep.From), orDash(rep.To))
	if len(rep.Accounts) == 0 {
		fmt.Fprintln(out, "No account traded or was recorded in the period.")
	} else {
		fmt.Fprintln(out, "Per account: equity change = positions' net P&L + moved in or out + what no position owns + unexplained (in the settle currency).")
		tw := newTable(out)
		tw.row("  EXCHANGE\tCREDENTIAL\tCCY\tEQUITY CHANGE\tPOSITIONS\tMOVED\tUNOWNED\tUNEXPLAINED\tTOLERANCE\tVERDICT")
		for _, a := range rep.Accounts {
			tw.row("  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", orDash(a.ExchangeID), orDash(a.CredentialID), orDash(a.Currency),
				equityCell(a, a.EquityChange), equityCell(a, a.PositionNet), equityCell(a, a.Moved), equityCell(a, a.Unowned), equityCell(a, a.Unexplained),
				equityCell(a, a.Tolerance), verdictOf(a.Status))
		}
		tw.flush()
		for _, a := range rep.Accounts {
			if a.From != nil && a.To != nil {
				fmt.Fprintf(out, "  %s %s: from the snapshot of %s (%s) to the one of %s (%s)\n", orDash(a.ExchangeID), orDash(a.CredentialID),
					ts(a.From.TakenAt), a.From.Total, ts(a.To.TakenAt), a.To.Total)
			}
			for _, issue := range a.Issues {
				fmt.Fprintf(out, "  %s %s: %s\n", orDash(a.ExchangeID), orDash(a.CredentialID), clean(issue))
			}
		}
	}

	fmt.Fprintf(out, "Positions closed in the period: %d match their ledger, %d differ, %d cannot be judged\n",
		rep.Matching, rep.Differing, rep.Incomplete)
	if len(rep.Positions) > 0 {
		tw := newTable(out)
		tw.row("  POSITION\tSYMBOL\tVERDICT\tNET (GEMBO)\tNET (LEDGER)\tDIFFERENCE")
		for _, p := range rep.Positions {
			tw.row("  %s\t%s\t%s\t%s\t%s\t%s", orDash(p.PositionID), orDash(p.Symbol), verdictOf(p.Status), p.Net.Gembo, p.Net.Ledger, p.Net.Difference)
		}
		tw.flush()
		fmt.Fprintln(out, "  (gembo pnl reconcile ID names what is off)")
	}

	if withEntries {
		for _, a := range rep.Accounts {
			if len(a.MovedEntries) == 0 {
				continue
			}
			fmt.Fprintf(out, "Deposits, withdrawals and transfers of %s %s:\n", orDash(a.ExchangeID), orDash(a.CredentialID))
			tw := newTable(out)
			tw.row("  TIME\tKIND\tCHANGE\tCCY\tROW")
			for _, e := range a.MovedEntries {
				tw.row("  %s\t%s\t%s\t%s\t%s", ts(e.At), orDash(e.Kind), e.Change, orDash(e.Currency), orDash(e.Key))
			}
			tw.flush()
		}
		for _, a := range rep.Accounts {
			if len(a.UnownedEntries) == 0 {
				continue
			}
			fmt.Fprintf(out, "Ledger rows of %s %s that no position owns:\n", orDash(a.ExchangeID), orDash(a.CredentialID))
			tw := newTable(out)
			tw.row("  TIME\tTYPE\tSYMBOL\tCHANGE\tCCY\tTRADE ID\tORDER ID\tROW")
			for _, e := range a.UnownedEntries {
				tw.row("  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", ts(e.At), orDash(e.Type), orDash(e.Symbol), e.Change, orDash(e.Currency), orDash(e.TradeID), orDash(e.OrderID), orDash(e.Key))
			}
			tw.flush()
		}
	}
	fmt.Fprintf(out, "Computed %s\n", ts(rep.ComputedAt))
}

// equityCell is an amount of an account, or a dash for an account that was not
// compared because it has no two snapshots.
func equityCell(a AccountReconciliation, d decimal.Decimal) string {
	if a.From == nil || a.To == nil {
		return "-"
	}
	return d.String()
}
