package gembocli

// The market data the opportunities are computed from (issue #134): what to look
// at when a number there differs from a venue's own screen. This file holds what
// the markets, tickers and funding-rates commands share.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// defaultListLimit is how many rows of a list are shown when -limit is not
// given. An exchange lists hundreds of contracts.
const defaultListLimit = 20

const exchangesDescription = `List the exchanges the API serves market data for.
`

func (a *app) exchanges(ctx context.Context, args []string) error {
	fs := a.flags("exchanges", "gembo exchanges", exchangesDescription)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("exchanges takes no arguments, not %q", rest[0])
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/exchanges", nil, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return fmt.Errorf("read exchanges: %w", err)
	}
	if len(ids) == 0 {
		a.println("none: the API serves no exchange")
		return nil
	}
	slices.Sort(ids)
	for _, id := range ids {
		a.println(clean(id))
	}
	return nil
}

// listFlags narrow a list.
type listFlags struct {
	symbol string
	limit  int
	// given is whether either was given, which only a list takes.
	given    bool
	limitSet bool
}

func (l *listFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&l.symbol, "symbol", "", "only symbols that contain this text, like BTC")
	fs.IntVar(&l.limit, "limit", defaultListLimit, "show at most this many symbols of a list; 0 shows all (with -json, all unless -limit is given)")
}

func (l *listFlags) check(fs *flag.FlagSet) error {
	symbolSet := flagSet(fs, "symbol")
	l.limitSet = flagSet(fs, "limit")
	l.given = symbolSet || l.limitSet
	l.symbol = strings.TrimSpace(l.symbol)
	// An unset variable in a script must not widen what is asked.
	if symbolSet && l.symbol == "" {
		return usagef("-symbol is empty")
	}
	if l.limit < 0 {
		return usagef("-limit must not be negative")
	}
	return nil
}

// marketArgs reads the arguments of a market data command: an exchange, and a
// symbol for one contract of it.
func marketArgs(command string, rest []string, l listFlags) (exchange, symbol string, err error) {
	for _, r := range rest {
		// The flag package stops at the first argument, so a flag after it would
		// be taken for a symbol.
		if strings.HasPrefix(r, "-") {
			return "", "", usagef("%s: flags go before the arguments, so %q was not read as one", command, r)
		}
		if strings.TrimSpace(r) == "" {
			return "", "", usagef("%s: an argument is empty", command)
		}
	}
	switch len(rest) {
	case 0:
		return "", "", nil
	case 1:
		return strings.ToLower(strings.TrimSpace(rest[0])), "", nil
	case 2:
		if l.given {
			return "", "", usagef("-symbol and -limit narrow a list: they do not go with a SYMBOL")
		}
		return strings.ToLower(strings.TrimSpace(rest[0])), strings.TrimSpace(rest[1]), nil
	}
	return "", "", usagef("%s takes an exchange and a symbol, not %d arguments", command, len(rest))
}

// exchangePath is a route of one exchange: kind is markets, tickers or
// funding-rates, and symbol is empty for the list.
func exchangePath(exchange, kind, symbol string) string {
	p := "/v1/exchanges/" + url.PathEscape(exchange) + "/" + kind
	if symbol != "" {
		p += "/" + url.PathEscape(symbol)
	}
	return p
}

// readExchange reads a route of one exchange, and says what to look at when the
// API has no such thing. command is the gembo command that lists them.
func (a *app) readExchange(ctx context.Context, command, what, exchange, symbol string) (json.RawMessage, time.Time, error) {
	raw, at, err := a.callAt(ctx, http.MethodGet, exchangePath(exchange, command, symbol), nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		return raw, at, err
	}
	if symbol == "" {
		return nil, at, fmt.Errorf("%w\n%q names the exchanges the API serves", err, a.command("exchanges"))
	}
	base, _, _ := strings.Cut(symbol, "/")
	return nil, at, fmt.Errorf("%w\nthe API has no %s for %s on %s. See what it has with %q, and the exchanges with %q",
		err, what, clean(symbol), clean(exchange),
		a.command(command+" -symbol "+shellWord(base)+" "+shellWord(exchange)), a.command("exchanges"))
}

// listed is one row of a list as the API wrote it, and as it was read.
type listed[T any] struct {
	raw json.RawMessage
	v   T
}

// narrowed is the part of a list that was asked for.
type narrowed[T any] struct {
	shown         []listed[T]
	matching, all int
}

// narrow filters a list by -symbol, puts it in the order of its symbols, since
// the API's has none, and cuts it to -limit. The default limit is for a screen:
// -json gets every row unless one was asked for.
func narrow[T any](raw json.RawMessage, symbolOf func(T) string, l listFlags, asJSON bool) (narrowed[T], error) {
	var out narrowed[T]
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return out, err
	}
	out.all = len(rows)
	want := strings.ToUpper(l.symbol)
	for _, r := range rows {
		row := listed[T]{raw: r}
		if err := json.Unmarshal(r, &row.v); err != nil {
			return out, err
		}
		if strings.Contains(strings.ToUpper(symbolOf(row.v)), want) {
			out.shown = append(out.shown, row)
		}
	}
	out.matching = len(out.shown)
	slices.SortStableFunc(out.shown, func(x, y listed[T]) int { return strings.Compare(symbolOf(x.v), symbolOf(y.v)) })
	if l.limit > 0 && (!asJSON || l.limitSet) && len(out.shown) > l.limit {
		out.shown = out.shown[:l.limit]
	}
	return out, nil
}

// data is the rows to show, as the API wrote them.
func (n narrowed[T]) data() (json.RawMessage, error) {
	rows := make([]json.RawMessage, len(n.shown))
	for i, r := range n.shown {
		rows[i] = r.raw
	}
	return json.Marshal(rows)
}

// foot says what a list leaves out.
func (n narrowed[T]) foot(out *bytes.Buffer) {
	switch {
	case len(n.shown) < n.matching:
		fmt.Fprintf(out, "showing %d of %d matching (%d in all): -limit 0 shows every one\n", len(n.shown), n.matching, n.all)
	case n.matching < n.all:
		fmt.Fprintf(out, "%d matching of %d in all\n", n.matching, n.all)
	}
}

// none writes why a list has no rows, and says whether it has none.
func (n narrowed[T]) none(out *bytes.Buffer, what string) bool {
	switch {
	case n.all == 0:
		fmt.Fprintf(out, "none: the API has no %s here. Is market-data-collector running?\n", what)
	case n.matching == 0:
		fmt.Fprintf(out, "none match -symbol (%d in all)\n", n.all)
	default:
		return false
	}
	return true
}

// readingOf is a reading of the rows of a list, with the text render writes.
func readingOf[T any](n narrowed[T], render func(out *bytes.Buffer)) (reading, error) {
	data, err := n.data()
	if err != nil {
		return reading{}, fmt.Errorf("encode output: %w", err)
	}
	var out bytes.Buffer
	render(&out)
	return reading{text: out.Bytes(), data: data}, nil
}
