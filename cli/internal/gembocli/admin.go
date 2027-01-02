package gembocli

// What gembo-admin asks of the admin API besides the platform halt (halt.go):
// "health", and "flush", which clears the market data Gembo keeps in Redis for
// every user (issues #146 and #401).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

const adminHealthDescription = `Say whether the admin API answers, and exit 1 when it does not, or when the
address is another API's. It needs no sign-in.
`

func (a *app) adminHealth(ctx context.Context, args []string) error {
	fs := a.flags("health", "gembo-admin health", adminHealthDescription)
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
	health, raw, err := a.readAdminHealth(ctx, t)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	a.printf("The admin API %s answers (environment %s).\n", t, orDash(clean(health.Environment)))
	return nil
}

// readAdminHealth asks the API at t, with no token, whether it is up, and holds
// it to being the admin API: gembo-admin speaks to that one alone, and "auth
// login" asks this before it takes a password.
func (a *app) readAdminHealth(ctx context.Context, t *apiTarget) (AdminHealth, json.RawMessage, error) {
	var health AdminHealth
	raw, err := a.newClient(t.base).call(ctx, http.MethodGet, "/v1/health", nil, nil)
	if err != nil {
		return health, nil, fmt.Errorf("the API %s does not answer: %w", t, err)
	}
	if err := json.Unmarshal(raw, &health); err != nil || health.Status != "ok" {
		return health, nil, fmt.Errorf("the API %s answered, but not that it is ok: %s", t, quote(raw))
	}
	if health.API != adminAPIName {
		return health, nil, fmt.Errorf("%s is not the admin API, and gembo-admin speaks to that one alone. "+
			"The admin API has an address of its own (port 8082 on the trading host by default)", t)
	}
	return health, raw, nil
}

const flushDescription = `For staff: delete the market data Gembo keeps in Redis, for every user. The
collectors and the arbitrage worker write it again. Users' balances and position
feed heartbeats stay, and tokens that were logged out stay logged out. It asks
once; -yes goes ahead without asking.
`

func (a *app) flush(ctx context.Context, args []string) error {
	var yes bool
	fs := a.flags("flush", "gembo-admin flush [-yes]", flushDescription)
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
		question := fmt.Sprintf("This deletes the market data of every user from Redis, until the collectors write it again.\nDelete it on %s?", a.target)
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
