package gembocli

// A user's pause of their own trading (issue #398). It is apart from halt and
// resume, which set and clear the kill switch that holds every user.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

const tradingPausePath = "/v1/trading/pause"

const tradingUsage = `usage:
  gembo trading status   whether you paused your own trading, and what can open once you resume
  gembo trading pause    send nothing more that opens or adds to your positions
  gembo trading resume   let it go on again`

func (a *app) trading(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("trading needs a subcommand\n\n%s", tradingUsage)
	}
	switch args[0] {
	case "status":
		return a.tradingPause(ctx, "trading status", http.MethodGet, args[1:],
			"Say whether you paused your own trading, and how many waiting trades and entries\nby rules can open once you resume. It changes nothing.\n")
	case "pause":
		return a.tradingPause(ctx, "trading pause", http.MethodPost, args[1:],
			"Pause your own trading: nothing that opens or adds to your positions is sent until\ntrading resume. Closing, reducing, stop-losses, exit rules and added margin go on,\nand an order already sent can still fill. Waiting trades and entries are held, not\ncancelled: they still expire, and can open after a resume. It touches nobody else;\nhalt holds everyone.\n")
	case "resume":
		return a.tradingPause(ctx, "trading resume", http.MethodDelete, args[1:],
			"End your own pause. Waiting trades and entries by rules can then open by\nthemselves. It does not clear the kill switch (resume).\n")
	}
	return usagef("unknown trading subcommand %q\n\n%s", args[0], tradingUsage)
}

// tradingPause asks for or changes the pause and prints it as it then is.
func (a *app) tradingPause(ctx context.Context, name, method string, args []string, description string) error {
	fs := a.flags(name, "gembo "+name, description)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("%s takes no arguments, not %q", name, rest[0])
	}
	raw, err := a.call(ctx, method, tradingPausePath, nil, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimPrefix(name, "trading "), err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var p TradingPause
	if err := json.Unmarshal(raw, &p); err != nil {
		return fmt.Errorf("read the trading pause: %w", err)
	}
	waiting := fmt.Sprintf("Waiting trades: %d. Entries by rules: %d.", p.WaitingTrades, p.WaitingEntries)
	if p.PausedAt != nil {
		a.printf("Your trading is PAUSED at %s since %s: nothing that opens or adds to a position is sent.\n"+
			"Closing, reducing, stop-losses, exit rules and added margin go on.\n"+
			"%s They are held, and can open after: %s\n",
			a.target, ts(*p.PausedAt), waiting, a.command("trading resume"))
		return nil
	}
	a.printf("Your trading is not paused at %s.\n%s They open by themselves when their conditions are met.\n",
		a.target, waiting)
	return nil
}
