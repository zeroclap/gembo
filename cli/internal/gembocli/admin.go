package gembocli

// "health" asks whether an API is up, and "flush" clears what it keeps in Redis
// (issue #146).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

const healthDescription = `Say whether the API answers, and exit 1 when it does not. It needs no sign-in.
That is all it checks: not the API's database or Redis, and not whether
position-manager or a collector is running ("gembo guard" says the former).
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
	raw, err := newClient(t.base, a.timeout).call(ctx, http.MethodGet, "/v1/health", nil, nil)
	if err != nil {
		return fmt.Errorf("the API %s does not answer: %w", t, err)
	}
	var reply struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Status != "ok" {
		return fmt.Errorf("the API %s answered, but not that it is ok: %s", t, quote(raw))
	}
	if a.asJSON {
		return a.emit(raw)
	}
	a.printf("The API %s answers.\n", t)
	return nil
}

const flushDescription = `Delete what the API keeps in Redis: its market data, which the collectors and
the arbitrage worker write again, and today also every user's balances and
position feed heartbeats (issue #149). Until account-data-collector writes those
again, balances are missing and position-manager holds its automatic orders.
Tokens that were logged out stay logged out.
`

func (a *app) flush(ctx context.Context, args []string) error {
	var yes bool
	fs := a.flags("flush", "gembo flush [-yes]", flushDescription)
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("flush takes no arguments, not %q", rest[0])
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	// Signed in first, so that the question names the API it will go to.
	if _, err := a.api(); err != nil {
		return err
	}
	if !yes {
		question := fmt.Sprintf("This deletes the market data the API keeps in Redis, and today also every user's balances and position feed heartbeats: until they are written again, position-manager holds its automatic orders.\nDelete them on %s?", a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}
	raw, err := a.call(ctx, http.MethodDelete, "/v1/flush", nil, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var reply struct {
		DeletedKeys *int64 `json:"deleted_keys"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || reply.DeletedKeys == nil {
		return fmt.Errorf("flushed, but the reply does not say how many keys were deleted: %s", quote(raw))
	}
	a.printf("Deleted %d key(s) from the Redis of %s.\n", *reply.DeletedKeys, a.target)
	return nil
}
