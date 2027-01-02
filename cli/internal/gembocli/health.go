package gembocli

// "gembo health" asks whether the API is up (issue #146).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const healthDescription = `Say whether the API answers, and exit 1 when it does not. It needs no sign-in.
It also shows, for each venue, how much of the last week of funding settlements
market-data-collector has stored, as the collector reports it; that never
changes the exit status. Nothing else is checked: not the API's database, and
not whether position-manager is running ("gembo guard" says that).
`

func (a *app) health(ctx context.Context, args []string) error {
	fs := a.flags("health", "gembo health", healthDescription)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("health takes no arguments, not %q", rest[0])
	}
	t, err := a.chooseAPI()
	if err != nil {
		return err
	}
	// A client of its own, with no token: the route takes none.
	raw, err := a.newClient(t.base).call(ctx, http.MethodGet, "/v1/health", nil, nil)
	if err != nil {
		return fmt.Errorf("the API %s does not answer: %w", t, err)
	}
	var reply Health
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Status != "ok" {
		return fmt.Errorf("the API %s answered, but not that it is ok: %s", t, quote(raw))
	}
	if a.asJSON {
		return a.emit(raw)
	}
	a.printf("The API %s answers.\n", t)
	a.printFundingHistory(reply)
	return nil
}

// printFundingHistory shows how far the collector has come with the funding
// history, when the API says anything of it.
func (a *app) printFundingHistory(h Health) {
	if h.FundingHistoryError != "" {
		a.printf("\nHow much funding history is stored could not be read: %s.\n", clean(h.FundingHistoryError))
		return
	}
	if len(h.FundingHistory) == 0 {
		return
	}
	var out bytes.Buffer
	tw := newTable(&out)
	tw.row("VENUE\tCONTRACTS\tCOMPLETE\tPENDING\tERRORS\tNEWEST SETTLEMENT")
	for _, v := range h.FundingHistory {
		if !v.Reported {
			tw.row("%s\tnot reported by market-data-collector", clean(v.ExchangeID))
			continue
		}
		newest := "none"
		if v.NewestSettlementAgeSeconds != nil {
			newest = spanText(max(0, time.Duration(*v.NewestSettlementAgeSeconds)*time.Second)) + " ago"
		}
		tw.row("%s\t%d\t%d\t%d\t%d\t%s", clean(v.ExchangeID), v.Tracked, v.Complete, v.Pending, v.Errors, newest)
	}
	tw.flush()
	a.printf("\nFunding history of the last 7 days:\n%s", out.String())
}
