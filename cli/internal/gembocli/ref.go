package gembocli

// A REF names an opportunity in a few characters (issue #209), so that a row of
// `opportunities` can be named in the next command without retyping its symbol
// and venues. It is the first 6 characters of Crockford's base32 of the first 4
// bytes of the SHA-256 of the opportunity's key: the same for every operator and
// across recomputes. This command line resolves it against the list it reads;
// the API only ever receives the key.

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const refLen = 6

var crockford = base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding)

// refOf is the REF of an opportunity's key, and "" of no key.
func refOf(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return crockford.EncodeToString(sum[:4])[:refLen]
}

// parseRef reads a REF as it is typed: Crockford's base32 takes either case, I
// and L for 1, and O for 0.
func parseRef(s string) (string, bool) {
	ref := strings.NewReplacer("I", "1", "L", "1", "O", "0").Replace(strings.ToUpper(strings.TrimSpace(s)))
	if len(ref) != refLen {
		return "", false
	}
	if _, err := crockford.DecodeString(ref + "0"); err != nil {
		return "", false
	}
	return ref, true
}

// ref is the REF of a row, or — for one without a key.
func (r opportunityRow) ref() string {
	if ref := refOf(r.arb.Key); ref != "" {
		return ref
	}
	return noValue
}

// addIfRef adds a row to those a REF names, unless the REF does not name it or
// the trade is there already: a REF names a trade once, however many rows of it
// the API holds.
func addIfRef(named []opportunityRow, row opportunityRow, ref string) []opportunityRow {
	if refOf(row.arb.Key) != ref || slices.ContainsFunc(named, func(o opportunityRow) bool { return o.arb.Key == row.arb.Key }) {
		return named
	}
	return append(named, row)
}

// findRef reads every opportunity of a strategy, a page at a time, and returns
// those the REF names. A REF is a hash of the key that only this program
// computes, so that finding its row means looking at all of them; only the rows
// it names are kept.
func (a *app) findRef(ctx context.Context, kind, ref string) ([]opportunityRow, error) {
	var named []opportunityRow
	_, err := a.eachOpportunity(ctx, kind, func(raw json.RawMessage) error {
		// The key says whether the row is the one, so the rest of it is read only
		// then, and not for every row there is.
		var k struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(raw, &k); err != nil {
			return fmt.Errorf("read %s opportunities: %w", kind, err)
		}
		if refOf(k.Key) != ref {
			return nil
		}
		row, ok, err := parseOpportunityRow(kind, raw)
		if err != nil || !ok {
			return err
		}
		named = addIfRef(named, row, ref)
		return nil
	})
	return named, err
}

// resolveRef fills the symbol and the two exchanges of an open from the
// opportunity its REF names, among those of the strategy the flags make.
func (a *app) resolveRef(ctx context.Context, o *openFlags) error {
	kind := o.kind()
	matches, err := a.findRef(ctx, kind, o.ref)
	if err != nil {
		return fmt.Errorf("find REF %s: %w", o.ref, err)
	}
	switch len(matches) {
	case 1:
		o.symbol = matches[0].arb.Symbol
		o.long, o.short = matches[0].legs()
		return nil
	case 0:
		return a.noSuchRef(ctx, kind, o.ref)
	default:
		trades := make([]string, len(matches))
		for i, r := range matches {
			long, short := r.legs()
			trades[i] = pairRef{kind: kind, symbol: r.arb.Symbol, long: long, short: short}.String()
		}
		return fmt.Errorf("ambiguous REF %s: it names %s. Name the trade with -symbol, -long and -short", o.ref, strings.Join(trades, "; and "))
	}
}

// noSuchRef says why a REF was not found: it may be of the other strategy, which
// the flags of an open decide.
func (a *app) noSuchRef(ctx context.Context, kind, ref string) error {
	other, hint := kindSpread, "add -target-spread or -stop-loss-spread to open it"
	if kind == kindSpread {
		other, hint = kindFunding, "leave out -target-spread and -stop-loss-spread to open it"
	}
	// The other list only makes the message better: a failed read changes nothing.
	if rows, err := a.findRef(ctx, other, ref); err == nil && len(rows) > 0 {
		return fmt.Errorf("REF %s is a %s opportunity: %s", ref, other, hint)
	}
	return fmt.Errorf("no %s opportunity has REF %s now: %s lists them", kind, ref, a.command("opportunities "+kind))
}
