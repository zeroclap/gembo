package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// defaultBalanceStaleAfter is how old a reading may be before it is marked. The
// collector reads every venue every 15 seconds, so this is eight readings missed.
const defaultBalanceStaleAfter = 2 * time.Minute

const balancesDescription = `Show what each of your exchange accounts holds, per currency: free, used and
total, and how old each reading is.

These are the balances account-data-collector last stored, which it reads from
each venue every 15 seconds. They are not a read of the venue made now. The API
keeps a stored balance until it is replaced, so if the collector stops, the last
readings stay and grow old: any older than -stale-after is marked STALE, and
the command exits 1 after printing everything. Compare the numbers with the
venue's own screen before trusting them with an order.

A balance of zero is hidden unless -all.
` + watchDescription + `A watch goes on when a reading is STALE, and says so on stderr each time.
`

func (a *app) balances(ctx context.Context, args []string) error {
	var exchange string
	var all bool
	var w watchFlags
	staleAfter := defaultBalanceStaleAfter
	fs := a.flags("balances", "gembo balances [-exchange E] [-all] [-stale-after 2m] [-watch] [-interval 2s]", balancesDescription)
	fs.StringVar(&exchange, "exchange", "", "only this exchange")
	fs.BoolVar(&all, "all", false, "also list the balances that are zero")
	fs.DurationVar(&staleAfter, "stale-after", defaultBalanceStaleAfter, "mark a reading older than this as STALE")
	w.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("balances takes flags only, not %q", rest[0])
	}
	if staleAfter <= 0 {
		return usagef("-stale-after must be positive")
	}
	if err := w.check(fs); err != nil {
		return err
	}
	// An empty -exchange is a wrong command line, not a request for every
	// exchange: an unset variable in a script must not widen what is asked.
	exchangeSet := false
	fs.Visit(func(f *flag.Flag) { exchangeSet = exchangeSet || f.Name == "exchange" })
	exchange = strings.ToLower(strings.TrimSpace(exchange))
	path := "/v1/balances"
	if exchangeSet {
		if exchange == "" {
			return usagef("-exchange is empty")
		}
		path = "/v1/exchanges/" + url.PathEscape(exchange) + "/balances"
	}
	return a.printOrWatch(ctx, w, func(ctx context.Context) (reading, error) {
		return a.readBalances(ctx, path, staleAfter, all)
	})
}

func (a *app) readBalances(ctx context.Context, path string, staleAfter time.Duration, all bool) (reading, error) {
	raw, now, err := a.callAt(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return reading{}, err
	}
	var bs []Balance
	if err := json.Unmarshal(raw, &bs); err != nil {
		return reading{}, fmt.Errorf("read balances: %w", err)
	}
	stale := 0
	for _, b := range bs {
		if balanceStale(b, now, staleAfter) {
			stale++
		}
	}
	var out bytes.Buffer
	a.renderBalances(&out, bs, now, staleAfter, all)
	r := reading{text: out.Bytes(), data: raw}
	if stale > 0 {
		r.warning = fmt.Sprintf("%d of %d balance reading(s) are older than %s (or have no time): account-data-collector may not be running for that account", stale, len(bs), staleAfter)
	}
	return r, nil
}

// balanceStale says whether a reading is too old to be taken as current. One
// whose age cannot be worked out, for want of a time on it or on the API's
// reply, counts as stale.
func balanceStale(b Balance, now time.Time, staleAfter time.Duration) bool {
	if b.UpdatedAt.IsZero() || now.IsZero() {
		return true
	}
	return now.Sub(b.UpdatedAt) > staleAfter
}

func (a *app) renderBalances(out *bytes.Buffer, bs []Balance, now time.Time, staleAfter time.Duration, all bool) {
	fmt.Fprintf(out, "Balances on %s, as account-data-collector last stored them (not a live read of the venue)\n", a.target)
	var shown []Balance
	hidden := 0
	for _, b := range bs {
		if !all && b.Total.IsZero() && b.Free.IsZero() && b.Used.IsZero() {
			hidden++
			continue
		}
		shown = append(shown, b)
	}
	if len(bs) == 0 {
		fmt.Fprintf(out, "none stored: account-data-collector stores them for each credential (%s), and reads the credentials only when it starts\n", a.command("credentials list"))
		return
	}
	if len(shown) > 0 {
		tw := newTable(out)
		tw.row("EXCHANGE\tCREDENTIAL\tCURRENCY\tFREE\tUSED\tTOTAL\tREAD")
		for _, b := range shown {
			tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(b.ExchangeID), orDash(b.CredentialID), clean(b.Currency),
				b.Free, b.Used, b.Total, balanceAge(b, now, staleAfter))
		}
		tw.flush()
	}
	if hidden > 0 {
		fmt.Fprintf(out, "%d balance(s) of zero hidden (-all lists them)\n", hidden)
	}
}

// balanceAge is how old a reading is as of the API's time, and says STALE when
// it is too old.
func balanceAge(b Balance, now time.Time, staleAfter time.Duration) string {
	age := "age unknown"
	if !b.UpdatedAt.IsZero() && !now.IsZero() {
		age = spanText(max(0, now.Sub(b.UpdatedAt))) + " ago"
	}
	if balanceStale(b, now, staleAfter) {
		return age + " STALE"
	}
	return age
}
