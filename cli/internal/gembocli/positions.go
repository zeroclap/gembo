package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const positionsUsage = `Usage:
  gembo positions preflight [flags]   check an open against both venues' limits; sends nothing
  gembo positions open [REF] [flags]  preflight, ask, then create a position for position-manager to open
                                      (the same command as deals enter)
  gembo positions list [flags]        list positions
  gembo positions show ID             one position and its orders
  gembo positions funding ID          each funding payment of a position, with the sums
  gembo positions close ID            ask position-manager to close a position
  gembo positions wait ID             wait until a position is closed, open or failed
  gembo positions increase ID QTY     ask for both legs to grow by QTY, in the base asset
  gembo positions reduce ID QTY       ask for both legs to shrink by QTY
  gembo positions add-margin -leg long|short ID AMOUNT|-to-distance PCT
                                      ask for isolated margin to be added to a leg
  gembo positions auto-margin ID [on|off]
                                      show or set whether margin is added by itself near liquidation
  gembo positions margin-close ID [on|off]
                                      show or set whether both legs are closed before one is liquidated
  gembo positions delete ID           remove a pending position, one that never opened
`

func (a *app) positions(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("positions needs a subcommand\n\n%s", positionsUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "preflight":
		return a.preflight(ctx, rest)
	case "open":
		return a.open(ctx, "positions open", rest)
	case "list":
		return a.list(ctx, rest)
	case "show":
		return a.show(ctx, rest)
	case "funding":
		return a.positionFunding(ctx, rest)
	case "close":
		return a.closePosition(ctx, rest)
	case "wait":
		return a.wait(ctx, rest)
	case sizeIncrease, sizeReduce:
		return a.resize(ctx, sub, rest)
	case "add-margin":
		return a.addMargin(ctx, rest)
	case "auto-margin":
		return a.autoMargin(ctx, rest)
	case "margin-close":
		return a.marginClose(ctx, rest)
	case "delete":
		return a.deletePosition(ctx, rest)
	}
	return usagef("unknown positions subcommand %q\n\n%s", sub, positionsUsage)
}

// openFlags are the flags that describe an open. preflight reads the first
// part; open adds the credentials and the exit and price limits.
type openFlags struct {
	ref                       string // names the trade in place of symbol, long and short
	symbol, long, short       string
	sizeType, size, portion   string
	leverage                  int
	marginCapital, marginMode string

	longCred, shortCred string
	priceMin, priceMax  string
	maxImpact, slippage string // one limit under two names
	target, stopLoss    string
	maxHold             time.Duration

	// The least edge to open at, and the oldest quotes to open on, nil when not
	// given.
	minNetAPR, minNetSpread *decimal.Decimal
	maxOfferAge             *time.Duration

	yes bool
}

func (o *openFlags) register(fs *flag.FlagSet, forOpen bool) {
	fs.StringVar(&o.symbol, "symbol", "", "the perpetual, like BTC/USDT:USDT (required)")
	fs.StringVar(&o.long, "long", "", "the exchange to go long on (required)")
	fs.StringVar(&o.short, "short", "", "the exchange to go short on (required)")
	fs.StringVar(&o.sizeType, "size-type", string(SizeTypeQuantity), "what -size is: quantity (base units) or price (money, floored to whole steps)")
	fs.StringVar(&o.size, "size", "", "the total size (required)")
	fs.StringVar(&o.portion, "portion", "", "the size of each step; empty sends it in one order")
	fs.IntVar(&o.leverage, "leverage", 0, "leverage; 0 is the configured default")
	fs.StringVar(&o.marginCapital, "margin-capital", "", "declared collateral in USD; empty is unchecked")
	fs.StringVar(&o.marginMode, "margin-mode", "", "cross or isolated; the preflight warns about a mismatch with the configuration")
	fs.StringVar(&o.maxImpact, "max-impact", "", "the most, in percent, that the average fill of each order may be from the middle of its book; empty is no limit")
	if !forOpen {
		return
	}
	fs.StringVar(&o.longCred, "long-credential", "", "credential ID of the long account; empty takes the only one stored for that exchange")
	fs.StringVar(&o.shortCred, "short-credential", "", "credential ID of the short account; empty takes the only one stored for that exchange")
	fs.StringVar(&o.priceMin, "price-min", "", "stop stepping below this price")
	fs.StringVar(&o.priceMax, "price-max", "", "stop stepping above this price")
	fs.StringVar(&o.slippage, "slippage", "", "the older name of -max-impact; give one of the two")
	fs.StringVar(&o.target, "target-spread", "", "a spread position: close when the spread falls to this percent")
	fs.StringVar(&o.stopLoss, "stop-loss-spread", "", "a spread position: close when the spread widens to this percent")
	fs.Func("max-hold", "a spread position, or exit rules: close after this long, like 4h or 7d; 0 has no limit", holdFlag(&o.maxHold))
	fs.Func("min-net-apr", "a funding position: create nothing unless the net APR after fees is still at least this, in percent", decimalFlag(&o.minNetAPR))
	fs.Func("min-net-spread", "a spread position: create nothing unless the net spread is still at least this, in percent", decimalFlag(&o.minNetSpread))
	fs.Func("max-offer-age", "create nothing unless the older quote behind the API's read of the opportunity is at most this old, like 5s", ageFlag(&o.maxOfferAge))
	fs.BoolVar(&o.yes, "yes", false, "do not ask for confirmation; -min-net-apr, -min-net-spread and -max-offer-age still apply")
}

// check refuses what cannot be a request, before anything is asked of the API.
// The API checks all of it again: this only saves a round trip for a typo.
func (o *openFlags) check(forOpen bool) error {
	o.long = strings.ToLower(strings.TrimSpace(o.long))
	o.short = strings.ToLower(strings.TrimSpace(o.short))
	o.symbol = strings.TrimSpace(o.symbol)
	byLegs := o.ref == "" // the trade is named by -symbol, -long and -short
	switch {
	case !byLegs && (o.symbol != "" || o.long != "" || o.short != ""):
		return usagef("give a REF, or -symbol, -long and -short: not both")
	case byLegs && o.symbol == "":
		return usagef("-symbol is required")
	case byLegs && (o.long == "" || o.short == ""):
		return usagef("-long and -short are required")
	case byLegs && o.long == o.short:
		return usagef("-long and -short must be different exchanges")
	case o.size == "":
		return usagef("-size is required")
	case o.sizeType != string(SizeTypeQuantity) && o.sizeType != string(SizeTypePrice):
		return usagef("-size-type must be %s or %s", SizeTypeQuantity, SizeTypePrice)
	case o.leverage < 0:
		return usagef("-leverage must not be negative")
	case o.maxHold < 0:
		return usagef("-max-hold must not be negative")
	case o.maxHold > 0 && o.target == "" && o.stopLoss == "":
		// Only a spread position, one with a target or a stop-loss, keeps the
		// limit: the API drops it from any other without a word.
		return usagef("-max-hold needs -target-spread or -stop-loss-spread: without one the position would have no time limit")
	case o.maxHold%time.Second != 0:
		// The API counts whole seconds, and 0 means no limit: a fraction would
		// be cut off, and under a second would silently remove the limit.
		return usagef("-max-hold must be a whole number of seconds, like 90s or 4h")
	case o.minNetAPR != nil && o.kind() == kindSpread:
		return usagef("-min-net-apr is for a funding position, and -target-spread or -stop-loss-spread makes this a spread position: use -min-net-spread")
	case o.minNetSpread != nil && o.kind() == kindFunding:
		return usagef("-min-net-spread is for a spread position, one with -target-spread or -stop-loss-spread: use -min-net-apr")
	case o.maxImpact != "" && o.slippage != "":
		return usagef("give one of -max-impact and -slippage: they are one limit")
	}
	for _, n := range []struct{ flag, value string }{
		{"size", o.size}, {"portion", o.portion}, {"margin-capital", o.marginCapital},
		{"price-min", o.priceMin}, {"price-max", o.priceMax}, {"slippage", o.slippage},
		{"target-spread", o.target}, {"stop-loss-spread", o.stopLoss},
	} {
		if n.value == "" {
			continue
		}
		if _, err := decimal.NewFromString(n.value); err != nil {
			return usagef("-%s %q is not a number", n.flag, n.value)
		}
	}
	// A limit that is given is one: zero is not "no limit".
	for _, n := range []struct{ flag, value string }{{"max-impact", o.maxImpact}, {"slippage", o.slippage}} {
		if d, err := decimal.NewFromString(n.value); n.value != "" && (err != nil || !d.IsPositive()) {
			return usagef("-%s %q is not a positive number; leave it out for no limit", n.flag, n.value)
		}
	}
	return nil
}

// limit is the max impact of the open, from either flag, or empty.
func (o *openFlags) limit() string {
	if o.maxImpact != "" {
		return o.maxImpact
	}
	return o.slippage
}

type preflightRequest struct {
	Symbol          string `json:"symbol"`
	LongExchangeID  string `json:"long_exchange_id"`
	ShortExchangeID string `json:"short_exchange_id"`
	SizeType        string `json:"size_type"`
	RequestedSize   string `json:"requested_size"`
	PortionSize     string `json:"portion_size,omitempty"`
	Leverage        int    `json:"leverage,omitempty"`
	MarginCapital   string `json:"margin_capital,omitempty"`
	MarginMode      string `json:"margin_mode,omitempty"`
	MaxImpactPct    string `json:"max_impact_pct,omitempty"`
}

func (o *openFlags) preflightRequest() preflightRequest {
	return preflightRequest{
		Symbol: o.symbol, LongExchangeID: o.long, ShortExchangeID: o.short,
		SizeType: o.sizeType, RequestedSize: o.size, PortionSize: o.portion,
		Leverage: o.leverage, MarginCapital: o.marginCapital, MarginMode: o.marginMode,
		MaxImpactPct: o.limit(),
	}
}

// createRequest is the body of POST /v1/deals.
type createRequest struct {
	Enter             string `json:"enter"` // EnterNow or EnterWhen
	Symbol            string `json:"symbol"`
	LongExchangeID    string `json:"long_exchange_id"`
	LongCredentialID  string `json:"long_credential_id"`
	ShortExchangeID   string `json:"short_exchange_id"`
	ShortCredentialID string `json:"short_credential_id"`
	SizeType          string `json:"size_type"`
	RequestedSize     string `json:"requested_size"`
	PortionSize       string `json:"portion_size,omitempty"`
	PriceMin          string `json:"price_min,omitempty"`
	PriceMax          string `json:"price_max,omitempty"`
	MaxImpactPct      string `json:"max_impact_pct,omitempty"`
	Leverage          int    `json:"leverage,omitempty"`
	MarginCapital     string `json:"margin_capital,omitempty"`
	TargetSpreadPct   string `json:"target_spread_pct,omitempty"`
	StopLossSpreadPct string `json:"stop_loss_spread_pct,omitempty"`
	MaxHoldDuration   int64  `json:"max_hold_duration,omitempty"`

	// The offer that was shown, and what the API holds its own read of it
	// against.
	Offer         *createOffer `json:"offer,omitempty"`
	MinNetAPR     string       `json:"min_net_apr,omitempty"`
	MinNetSpread  string       `json:"min_net_spread,omitempty"`
	MaxOfferAgeMs int64        `json:"max_offer_age_ms,omitempty"`

	// Of an armed deal only (EnterWhen).
	ExpiresAt string `json:"expires_at,omitempty"`
	MinTopUSD string `json:"min_top_usd,omitempty"`
	// The rules of a deal that is entered and exited by them (issue #362).
	Entry *entryBlock `json:"entry,omitempty"`
	Exit  *exitBlock  `json:"exit,omitempty"`
}

// createOffer is the opportunity as it was shown, sent back with the open.
type createOffer struct {
	Key     string          `json:"key"`
	Version string          `json:"version"`
	Shown   json.RawMessage `json:"shown"`
}

// createRequest is the create that open sends; shown is the edge the operator
// was asked about.
func (o *openFlags) createRequest(longCred, shortCred string, shown edge) createRequest {
	req := createRequest{
		Enter:  EnterNow,
		Symbol: o.symbol, LongExchangeID: o.long, LongCredentialID: longCred,
		ShortExchangeID: o.short, ShortCredentialID: shortCred,
		SizeType: o.sizeType, RequestedSize: o.size, PortionSize: o.portion,
		PriceMin: o.priceMin, PriceMax: o.priceMax, MaxImpactPct: o.limit(),
		Leverage: o.leverage, MarginCapital: o.marginCapital,
		TargetSpreadPct: o.target, StopLossSpreadPct: o.stopLoss,
		MaxHoldDuration: int64(o.maxHold / time.Second),
		Offer:           shown.offer(),
	}
	if o.minNetAPR != nil {
		req.MinNetAPR = o.minNetAPR.String()
	}
	if o.minNetSpread != nil {
		req.MinNetSpread = o.minNetSpread.String()
	}
	if o.maxOfferAge != nil {
		req.MaxOfferAgeMs = o.maxOfferAge.Milliseconds()
	}
	return req
}

type preflightLeg struct {
	ExchangeID     string          `json:"exchange_id"`
	Price          decimal.Decimal `json:"price"`
	ContractsTotal decimal.Decimal `json:"contracts_total"`
	NotionalTotal  decimal.Decimal `json:"notional_total"`
}

type preflightResult struct {
	Symbol          string            `json:"symbol"`
	LongExchangeID  string            `json:"long_exchange_id"`
	ShortExchangeID string            `json:"short_exchange_id"`
	SizeType        string            `json:"size_type"`
	RequestedSize   decimal.Decimal   `json:"requested_size"`
	Steps           int               `json:"steps"`
	BaseQtyTotal    decimal.Decimal   `json:"base_qty_total"`
	OrderBaseQtys   []decimal.Decimal `json:"order_base_qtys"`
	Long            preflightLeg      `json:"long"`
	Short           preflightLeg      `json:"short"`
	Errors          []ErrorDetail     `json:"errors"`
	Warnings        []ErrorDetail     `json:"warnings"`
	CanOpen         bool              `json:"can_open"`

	Depth        *PairDepth   `json:"depth"`         // of the whole size
	PortionDepth *PairDepth   `json:"portion_depth"` // of one portion, when stepped
	DepthIssues  []DepthIssue `json:"depth_issues"`
}

// renderDepth says what the books say of the open: the impact from the middle of
// each leg's book, going in and coming out, or why it is not known.
func (r preflightResult) renderDepth(out *bytes.Buffer) {
	label := "depth"
	line := func(format string, args ...any) {
		fmt.Fprintf(out, "  %-9s "+format+"\n", append([]any{label}, args...)...)
		label = ""
	}
	if d := r.Depth; d != nil {
		for _, leg := range []struct {
			side string
			leg  LegDepth
		}{{"long", d.Long}, {"short", d.Short}} {
			line("%s %s: in %s, out %s (book %s)", leg.side, clean(leg.leg.ExchangeID),
				fillText(leg.leg.In), fillText(leg.leg.Out), bookAge(leg.leg))
		}
	}
	if d := r.PortionDepth; d != nil {
		line("one portion of %s: long in %s, out %s; short in %s, out %s", d.Quantity.Round(8),
			fillText(d.Long.In), fillText(d.Long.Out), fillText(d.Short.In), fillText(d.Short.Out))
	}
	for _, i := range r.DepthIssues {
		line("unknown: %s %s: %s", clean(i.ExchangeID), clean(i.Side), clean(i.Message))
	}
}

func (r preflightResult) render(out *bytes.Buffer) {
	fmt.Fprintf(out, "Open %s: long %s, short %s\n", clean(r.Symbol), clean(r.LongExchangeID), clean(r.ShortExchangeID))
	fmt.Fprintf(out, "  size      %s (%s); base quantity %s in %d order(s)\n",
		r.RequestedSize, clean(r.SizeType), r.BaseQtyTotal, len(r.OrderBaseQtys))
	if len(r.OrderBaseQtys) > 0 {
		qtys := make([]string, len(r.OrderBaseQtys))
		for i, q := range r.OrderBaseQtys {
			qtys[i] = q.String()
		}
		fmt.Fprintf(out, "  orders    %s (base quantity each, per leg)\n", strings.Join(qtys, ", "))
	}
	for _, leg := range []struct {
		name string
		leg  preflightLeg
	}{{"long", r.Long}, {"short", r.Short}} {
		fmt.Fprintf(out, "  %-9s %s: price %s, %s contracts, notional %s\n", leg.name,
			clean(leg.leg.ExchangeID), leg.leg.Price, leg.leg.ContractsTotal, leg.leg.NotionalTotal)
	}
	r.renderDepth(out)
	for _, w := range r.Warnings {
		fmt.Fprintf(out, "  warning   %s\n", describeItem(w))
	}
	for _, e := range r.Errors {
		fmt.Fprintf(out, "  error     %s\n", describeItem(e))
	}
	fmt.Fprintf(out, "  can open  %s\n", yesNo(r.CanOpen))
}

const preflightDescription = `Check an open against both venues' limits. It sends nothing and creates nothing.

It also reads both venues' order books, 50 levels each, and prints how far from
the middle of each the average fill of the size is, going in and coming out. A
leg whose impact is above the API's warning threshold, or whose levels do not
hold the size, is warned about; that never changes "can open".

With -max-impact P, "can open" is no when a leg of the largest order, the size
or one -portion of it, cannot be filled within P percent going in, or its book
cannot be checked. Coming out is shown and never refuses.
`

func (a *app) preflight(ctx context.Context, args []string) error {
	var o openFlags
	fs := a.flags("positions preflight", "gembo positions preflight [flags]", preflightDescription)
	o.register(fs, false)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("positions preflight takes flags only, not %q", rest[0])
	}
	if err := o.check(false); err != nil {
		return err
	}
	raw, res, err := a.runPreflight(ctx, o)
	if err != nil {
		return err
	}
	if a.asJSON {
		if err := a.emit(raw); err != nil {
			return err
		}
	} else {
		var out bytes.Buffer
		res.render(&out)
		a.write(out.Bytes())
	}
	if !res.CanOpen {
		return errReported
	}
	return nil
}

func (a *app) runPreflight(ctx context.Context, o openFlags) (json.RawMessage, preflightResult, error) {
	var res preflightResult
	raw, err := a.call(ctx, http.MethodPost, "/v1/positions/preflight-open", nil, o.preflightRequest())
	if err != nil {
		return nil, res, err
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, res, fmt.Errorf("read preflight reply: %w", err)
	}
	return raw, res, nil
}

// String names a credential in a message that asks the operator to pick one.
func (c Credential) String() string {
	return fmt.Sprintf("%s (%s, id %s)", orDash(c.Title), clean(c.ExchangeID), clean(c.ID))
}

// pickCredential finds the account that trades one leg. A flag names it by ID.
// With none, the one stored for the exchange is used, and with two or more the
// operator is asked to name one, because a guess would trade the wrong account.
func pickCredential(creds []Credential, exchange, id, flagName string) (Credential, error) {
	if id != "" {
		for _, c := range creds {
			if c.ID != id {
				continue
			}
			if c.ExchangeID != exchange {
				return Credential{}, fmt.Errorf("-%s %s is a %s credential, not %s", flagName, clean(id), clean(c.ExchangeID), exchange)
			}
			return c, nil
		}
		return Credential{}, fmt.Errorf("-%s %s is not one of your stored credentials", flagName, clean(id))
	}
	var matches []Credential
	for _, c := range creds {
		if c.ExchangeID == exchange {
			matches = append(matches, c)
		}
	}
	switch len(matches) {
	case 0:
		return Credential{}, fmt.Errorf("no credential is stored for %s", exchange)
	case 1:
		return matches[0], nil
	}
	names := make([]string, len(matches))
	for i, c := range matches {
		names[i] = c.String()
	}
	return Credential{}, fmt.Errorf("more than one credential is stored for %s, name one with -%s: %s", exchange, flagName, strings.Join(names, "; "))
}

// pickCredentials reads the stored credentials and finds the accounts that trade
// the two legs.
func (a *app) pickCredentials(ctx context.Context, o openFlags) (long, short Credential, err error) {
	raw, err := a.call(ctx, http.MethodGet, "/v1/account/credentials", nil, nil)
	if err != nil {
		return long, short, fmt.Errorf("list credentials: %w", err)
	}
	var creds []Credential
	if err := json.Unmarshal(raw, &creds); err != nil {
		return long, short, fmt.Errorf("read credentials: %w", err)
	}
	if long, err = pickCredential(creds, o.long, o.longCred, "long-credential"); err != nil {
		return long, short, err
	}
	short, err = pickCredential(creds, o.short, o.shortCred, "short-credential")
	return long, short, err
}

var (
	errGuardRefuses = errors.New("the order guard would refuse this open, so nothing was created")
	errNotListening = errors.New("position-manager is not listening, so nothing was created")
)

// guardSummary says, for the confirmation, whether what is about to be asked can
// be sent, and returns why not when the open would be refused outright: with
// position-manager not listening the API takes no open, nor from a user who
// paused their trading, and with the platform halted, the mode off or a cap
// unset, a position would be created only to fail.
// dry_run is not that, since it records what it would send. When the guard cannot
// be read, the API and position-manager still decide.
func (a *app) guardSummary(ctx context.Context) (summary string, refusal error) {
	g, _, err := a.readGuard(ctx)
	if err != nil {
		return "order guard: could not be read (" + clean(err.Error()) + ")", nil
	}
	switch {
	case g.Listening != nil && !*g.Listening:
		return "position-manager: not listening (stopped or still starting), so this open would not reach it", errNotListening
	case g.stopped() != "":
		return "order guard: this will not be opened: " + g.stopped(), errGuardRefuses
	case g.Settings == nil:
		return "order guard: position-manager has not published its settings, so nothing is enforced or sent yet", nil
	case g.Settings.Mode != modeLive && g.Settings.Mode != modeDryRun:
		return fmt.Sprintf("order guard: mode is %s, so nothing will be sent to a venue", clean(g.Settings.Mode)), errGuardRefuses
	case len(g.MissingCaps) > 0:
		return "order guard: caps are not set (" + clean(strings.Join(g.MissingCaps, ", ")) + "), so position-manager will refuse this", errGuardRefuses
	case g.Settings.Mode == modeDryRun:
		return "order guard: mode is dry_run, so nothing will be sent to a venue", nil
	}
	return "order guard: mode live, not halted, your trading not paused", nil
}

const openDescription = `Check an open, show the edge being bought, ask, then create a position.
position-manager opens it: this command only creates the request, and the order
guard decides whether anything is sent. "positions open" and "deals enter" are
one command: the position is the deal entered now (POST /v1/deals).

An open the API refuses for what the market or the venues showed is kept as a
failed deal ("deals show"). Nothing is recorded when this command stops before
it asks: the preflight, the guard or a minimum edge.

The check is the preflight, with what both venues' order books say of the size:
a thin book warns and does not stop the open, unless you give -max-impact.

-max-impact P, in percent, is the most that the average fill of an order may be
from the middle of its book, going in, on either leg. The API creates nothing
when a book is over it or cannot be checked, and position-manager reads both
books again right before each order, the pair of a single open and each
-portion of a stepped one. An order over it is not sent, the reason is on the
position, and what is already open stays. No close is ever held back by it.
-slippage is the older name of the same limit.

The edge is the opportunity for the pair as the API has it just before the
question: for a funding position the net rate, APR, net APR after fees, open
spread and next payment; for a spread position the spread, the round-trip fees
and the net spread.

The trade is named by -symbol, -long and -short, or by the REF that
opportunities shows beside it. A REF is looked up among the funding
opportunities, or the spread ones when -target-spread or -stop-loss-spread is
given.

-min-net-apr, or -min-net-spread for a spread position, creates nothing and exits
1 when the edge is lower than that, or there is no opportunity for the pair. It
is read again after you answer, just before the position is created, and the API
is sent the minimum too: it reads the opportunity itself when it receives the
request and creates nothing when the edge is lower by then, or gone.
-max-offer-age does the same for the age of the older quote behind the API's
read. The API keeps what it read on the position, and what you were shown when
that had changed. The edge can still move before position-manager's orders fill.
`

// open is "positions open" and "deals enter": command is the one that was run.
func (a *app) open(ctx context.Context, command string, args []string) error {
	var o openFlags
	fs := a.flags(command, "gembo "+command+" [REF] [flags]", openDescription)
	o.register(fs, true)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	// The REF may stand before the flags, after them or among them.
	if len(rest) > 0 {
		ref, ok := parseRef(rest[0])
		if !ok {
			return usagef("%s takes a REF of %d characters, as opportunities shows it, and flags: not %q", command, refLen, rest[0])
		}
		o.ref = ref
		if rest, err = a.parse(fs, rest[1:]); err != nil {
			return err
		}
		if len(rest) > 0 {
			return usagef("%s takes one REF and flags, not also %q", command, rest[0])
		}
	}
	if err := o.check(true); err != nil {
		return err
	}
	if err := a.needYesForJSON(o.yes); err != nil {
		return err
	}
	if o.ref != "" {
		if err := a.resolveRef(ctx, &o); err != nil {
			return err
		}
	}

	longCred, shortCred, err := a.pickCredentials(ctx, o)
	if err != nil {
		return err
	}

	preRaw, pre, err := a.runPreflight(ctx, o)
	if err != nil {
		return err
	}
	guard, refusal := a.guardSummary(ctx)
	// The edge is read last, so that it is as fresh as it can be at the question.
	opp := a.readEdge(ctx, o)
	least, _ := o.minimum()
	if !a.asJSON {
		var out bytes.Buffer
		pre.render(&out)
		fmt.Fprintf(&out, "  accounts  long %s; short %s\n", longCred, shortCred)
		opp.render(&out, least != nil)
		fmt.Fprintf(&out, "  %s\n", guard)
		a.write(out.Bytes())
	}
	// result is what -json prints: what was read, and the position if one was made.
	result := func(position json.RawMessage) error {
		return a.emit(map[string]any{"preflight": preRaw, "opportunity": opp.raw(), "position": position})
	}
	if !pre.CanOpen || refusal != nil {
		if a.asJSON {
			if refusal != nil {
				a.eprintf("gembo: %s\n", guard)
			}
			if err := result(nil); err != nil {
				return err
			}
			return errReported
		}
		if !pre.CanOpen {
			return errors.New("the preflight refuses this open, so nothing was created")
		}
		return refusal
	}
	if err := opp.below(o); err != nil {
		if a.asJSON {
			a.eprintf("gembo: %v\n", err)
			if err := result(nil); err != nil {
				return err
			}
			return errReported
		}
		return err
	}
	if !o.yes {
		if err := a.confirm(fmt.Sprintf("Create this position on %s?", a.target)); err != nil {
			return err
		}
		// The answer may have taken a while, and an edge can go in that time.
		if least != nil {
			if err := a.readEdge(ctx, o).below(o); err != nil {
				return fmt.Errorf("read again after your answer: %w", err)
			}
		}
	}

	posRaw, err := a.call(ctx, http.MethodPost, "/v1/deals", nil, o.createRequest(longCred.ID, shortCred.ID, opp))
	if err != nil {
		return nothingCreated(err)
	}
	if a.asJSON {
		return result(posRaw)
	}
	var p Position
	if err := json.Unmarshal(posRaw, &p); err != nil {
		return fmt.Errorf("read created position: %w", err)
	}
	deal := ""
	if p.DealID != "" {
		deal = ", deal " + clean(p.DealID)
	}
	a.printf("Created position %s (%s)%s. position-manager opens it; follow it with: %s\n",
		clean(p.ID), p.Status, deal, a.command("positions show "+clean(p.ID)))
	return nil
}

var knownStatuses = []PositionStatus{
	PositionStatusPending, PositionStatusOpening, PositionStatusOpen,
	PositionStatusPartiallyOpen, PositionStatusClosing, PositionStatusClosed,
	PositionStatusFailed,
}

func statusNames() string {
	names := make([]string, len(knownStatuses))
	for i, s := range knownStatuses {
		names[i] = string(s)
	}
	return strings.Join(names, ", ")
}

// parseStatuses checks a comma-separated list against the statuses a position
// has, so that a typo is an error and not an empty list.
func parseStatuses(list string) ([]string, error) {
	var out []string
	for _, s := range strings.Split(list, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		known := false
		for _, k := range knownStatuses {
			known = known || string(k) == s
		}
		if !known {
			return nil, usagef("-status %q is not a status: %s", s, statusNames())
		}
		out = append(out, s)
	}
	return out, nil
}

func (a *app) list(ctx context.Context, args []string) error {
	var status, symbol, order string
	var w watchFlags
	fs := a.flags("positions list", "gembo positions list [flags]", `List positions, newest first as the API returns them, with how far each leg is
from liquidation: the move of the price against it, in percent, that reaches
its liquidation price. A leg that cannot be judged says why, and is not safe.

With -sort risk the positions with a leg that cannot be judged come first, then
the others by their nearest leg.
`+watchDescription)
	fs.StringVar(&order, "sort", "", "risk: nearest to liquidation first")
	fs.StringVar(&status, "status", "", "only these statuses, comma separated: "+statusNames())
	fs.StringVar(&symbol, "symbol", "", "only this symbol")
	w.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("positions list takes flags only, not %q", rest[0])
	}
	if order != "" && order != "risk" {
		return usagef("-sort takes risk, not %q", order)
	}
	if err := w.check(fs); err != nil {
		return err
	}
	statuses, err := parseStatuses(status)
	if err != nil {
		return err
	}
	query := url.Values{}
	if len(statuses) > 0 {
		query.Set("status", strings.Join(statuses, ","))
	}
	if symbol != "" {
		query.Set("symbol", symbol)
	}
	return a.printOrWatch(ctx, w, func(ctx context.Context) (reading, error) {
		return a.readPositions(ctx, query, order == "risk")
	})
}

func (a *app) readPositions(ctx context.Context, query url.Values, byRisk bool) (reading, error) {
	raw, now, err := a.callAt(ctx, http.MethodGet, "/v1/positions", query, nil)
	if err != nil {
		return reading{}, err
	}
	var ps []PositionView
	if byRisk {
		if raw, ps, err = sortByRisk(raw); err != nil {
			return reading{}, err
		}
	} else if err := json.Unmarshal(raw, &ps); err != nil {
		return reading{}, fmt.Errorf("read positions: %w", err)
	}
	var out bytes.Buffer
	renderPositions(&out, ps, now)
	return reading{text: out.Bytes(), data: raw}, nil
}

// renderPositions writes a list of positions as of now, the API's time of
// reading it.
func renderPositions(out *bytes.Buffer, ps []PositionView, now time.Time) {
	if len(ps) == 0 {
		fmt.Fprintln(out, "no positions")
		return
	}
	tw := newTable(out)
	tw.row("ID\tSTATUS\tCLOSING FOR\tTYPE\tSYMBOL\tLONG\tSHORT\tFILLED LONG/SHORT (BASE)\tTO LIQUIDATION LONG/SHORT\tCREATED")
	for _, p := range ps {
		closing := "-"
		if p.Status == PositionStatusClosing {
			closing = closingFor(p.Position, now).String()
		}
		tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s/%s\t%s / %s\t%s", clean(p.ID), p.Status, closing, p.ArbitrageType,
			clean(p.Symbol), clean(p.LongExchangeID), clean(p.ShortExchangeID),
			p.LongFilledBaseQty, p.ShortFilledBaseQty, distanceText(p.LongRisk), distanceText(p.ShortRisk), ts(p.CreatedAt))
	}
	tw.flush()
}

// oneID reads the position ID argument of a command that takes only that.
func oneID(command string, rest []string) (string, error) {
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return "", usagef("%s takes one position ID", command)
	}
	return strings.TrimSpace(rest[0]), nil
}

func positionPath(id string, suffix string) string {
	return "/v1/positions/" + url.PathEscape(id) + suffix
}

func (a *app) show(ctx context.Context, args []string) error {
	var w watchFlags
	fs := a.flags("positions show", "gembo positions show [-watch] [-interval 2s] ID",
		"Show one position and its orders: what Gembo has stored about it.\n"+watchDescription)
	w.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := w.check(fs); err != nil {
		return err
	}
	id, err := oneID("positions show", rest)
	if err != nil {
		return err
	}
	return a.printOrWatch(ctx, w, func(ctx context.Context) (reading, error) {
		return a.readPosition(ctx, id)
	})
}

// readPosition reads a position, its orders and its margin transfers. All are
// read, or none is shown.
func (a *app) readPosition(ctx context.Context, id string) (reading, error) {
	posRaw, now, err := a.callAt(ctx, http.MethodGet, positionPath(id, ""), nil, nil)
	if err != nil {
		return reading{}, err
	}
	ordersRaw, err := a.call(ctx, http.MethodGet, positionPath(id, "/orders"), nil, nil)
	if err != nil {
		return reading{}, fmt.Errorf("list orders: %w", err)
	}
	var p PositionView
	if err := json.Unmarshal(posRaw, &p); err != nil {
		return reading{}, fmt.Errorf("read position: %w", err)
	}
	var orders []ExchangeOrder
	if err := json.Unmarshal(ordersRaw, &orders); err != nil {
		return reading{}, fmt.Errorf("read orders: %w", err)
	}
	transfers, transfersRaw, err := a.marginTransfers(ctx, id)
	if err != nil {
		return reading{}, err
	}
	data, err := json.Marshal(map[string]any{"position": posRaw, "orders": ordersRaw, "margin_transfers": transfersRaw})
	if err != nil {
		return reading{}, fmt.Errorf("encode output: %w", err)
	}
	var out bytes.Buffer
	renderPosition(&out, p, orders, now)
	renderMarginTransfers(&out, transfers)
	return reading{text: out.Bytes(), data: data}, nil
}

// renderMarginTransfers lists a position's margin transfers, when it has any.
func renderMarginTransfers(out *bytes.Buffer, transfers []MarginTransfer) {
	if len(transfers) == 0 {
		return
	}
	fmt.Fprintln(out, "Margin transfers:")
	for _, t := range transfers {
		line := fmt.Sprintf("  %s  %-5s %s %s  %s%s  (%s)",
			ts(t.RequestedAt), clean(t.Leg), t.Amount, clean(t.Coin), clean(string(t.State)), marginChange(t), clean(t.ID))
		if t.Source == MarginByAutoTopUp {
			line += "  by itself"
		}
		if t.Error != "" {
			line += ": " + clean(t.Error)
		}
		fmt.Fprintln(out, line)
	}
}

// pctOrUnknown is pct of a figure that may not be known.
func pctOrUnknown(d decimal.NullDecimal) string {
	if !d.Valid {
		return unknown
	}
	return pct(d.Decimal)
}

// renderPosition writes a position as of now, the API's time of reading it.
func renderPosition(out *bytes.Buffer, p PositionView, orders []ExchangeOrder, now time.Time) {
	fmt.Fprintf(out, "Position %s\n", clean(p.ID))
	status := string(p.Status)
	if p.Status == PositionStatusClosing {
		status = closingFor(p.Position, now).describe(staleAfterDefault)
	}
	fmt.Fprintf(out, "  status      %s (%s arbitrage)\n", status, p.ArbitrageType)
	if p.DealID != "" {
		fmt.Fprintf(out, "  deal        %s\n", clean(p.DealID))
	}
	fmt.Fprintf(out, "  symbol      %s\n", clean(p.Symbol))
	// Only a stepped open counts steps: one sent whole has none to report.
	steps := ""
	if p.StepsTotal > 1 {
		steps = fmt.Sprintf("; step %d of %d", p.StepsCompleted, p.StepsTotal)
	}
	fmt.Fprintf(out, "  requested   %s (%s), base quantity %s%s\n",
		p.RequestedSize, p.SizeType, dec(p.RequestedBaseQty), steps)
	for _, leg := range []struct {
		name, exchange, cred string
		entry, qty, mark     decimal.Decimal
		upnl, liq            decimal.Decimal
		exit                 decimal.Decimal
	}{
		{"long", p.LongExchangeID, p.LongCredentialID, p.LongEntryPrice, p.LongFilledBaseQty, p.LongMarkPrice, p.LongUnrealizedPnL, p.LongLiquidationPrice, p.LongExitPrice},
		{"short", p.ShortExchangeID, p.ShortCredentialID, p.ShortEntryPrice, p.ShortFilledBaseQty, p.ShortMarkPrice, p.ShortUnrealizedPnL, p.ShortLiquidationPrice, p.ShortExitPrice},
	} {
		fmt.Fprintf(out, "  %-11s %s, credential %s: filled %s base at %s, mark %s, exit %s, unrealized P&L %s, liquidation %s\n",
			leg.name, clean(leg.exchange), clean(leg.cred), dec(leg.qty), dec(leg.entry), dec(leg.mark), dec(leg.exit), dec(leg.upnl), dec(leg.liq))
	}
	for _, leg := range []struct {
		name string
		risk *LegRisk
	}{{"long", p.LongRisk}, {"short", p.ShortRisk}} {
		if leg.risk == nil {
			continue
		}
		from := ""
		if leg.risk.DistancePct.Valid {
			from = " of " + dec(leg.risk.Price.Decimal)
		}
		fmt.Fprintf(out, "  to liquidation  %s leg %s%s\n", leg.name, distanceText(leg.risk), from)
	}
	// As the venues last reported it; nothing yet for a position never read.
	if !p.LongCollateral.IsZero() || !p.ShortCollateral.IsZero() {
		fmt.Fprintf(out, "  margin      long collateral %s, ratio %s; short collateral %s, ratio %s\n",
			dec(p.LongCollateral), dec(p.LongMarginRatio), dec(p.ShortCollateral), dec(p.ShortMarginRatio))
	}
	fmt.Fprintf(out, "  funding     %s (total paid and received as the venues report it; not net of fees)\n", dec(p.TotalFundingPnL))
	renderLeaving(out, p.FundingTiming, now)
	renderRecent(out, p.RecentPayments)
	fmt.Fprintf(out, "  fees        long %s + %s, short %s + %s (entry + close, as the orders report them)\n",
		dec(p.LongEntryFees), dec(p.LongCloseFees), dec(p.ShortEntryFees), dec(p.ShortCloseFees))
	if p.ArbitrageType == ArbitrageTypeSpread {
		fmt.Fprintf(out, "  spread      entry %s%%, target %s%%, stop-loss %s%%, max hold %ds\n",
			dec(p.EntrySpreadPct), dec(p.TargetSpreadPct), dec(p.StopLossSpreadPct), p.MaxHoldDuration)
	}
	if p.MaxImpactPct.IsPositive() {
		fmt.Fprintf(out, "  max impact  %s%% on each open order; closing, as the books showed at the open: long %s, short %s\n",
			p.MaxImpactPct, pctOrUnknown(p.LongExitImpactPct), pctOrUnknown(p.ShortExitImpactPct))
	}
	if p.StopReason != StopReasonNone {
		fmt.Fprintf(out, "  stopped     %s\n", clean(string(p.StopReason)))
	}
	// A failed close closed nothing; the error line below says what happened.
	if p.CloseReason != "" && p.CloseReason != CloseReasonFailed {
		fmt.Fprintf(out, "  closed by   %s\n", clean(string(p.CloseReason)))
	}
	for _, l := range p.Liquidations {
		part, venue := "part of ", p.ShortExchangeID
		if l.Whole {
			part = ""
		}
		if l.Leg == "long" {
			venue = p.LongExchangeID
		}
		fmt.Fprintf(out, "  venue took  %sthe %s leg on %s (%s), %s\n", part, clean(l.Leg), clean(venue), clean(l.Kind), ts(l.At))
	}
	if p.ErrorMessage != "" {
		fmt.Fprintf(out, "  error       %s\n", clean(p.ErrorMessage))
	}
	fmt.Fprintf(out, "  created     %s, opened %s, closed %s\n", ts(p.CreatedAt), tsPtr(p.OpenedAt), tsPtr(p.ClosedAt))

	if len(orders) == 0 {
		fmt.Fprintln(out, "Orders: none")
		return
	}
	fmt.Fprintln(out, "Orders:")
	tw := newTable(out)
	tw.row("  CREATED\tLEG\tACTION\tSIDE\tEXCHANGE\tFILLED/REQUESTED (BASE)\tAVG PRICE\tFEE\tSTATUS")
	for _, o := range orders {
		tw.row("  %s\t%s\t%s\t%s\t%s\t%s/%s\t%s\t%s\t%s", ts(o.CreatedAt), clean(o.Leg), clean(o.Action),
			o.Side, clean(o.ExchangeID), o.FilledBaseQty, o.RequestedBaseQty, dec(o.AveragePrice), dec(o.FeeCost), clean(o.Status))
	}
	tw.flush()
}

func (a *app) closePosition(ctx context.Context, args []string) error {
	fs := a.flags("positions close", "gembo positions close ID", "Ask position-manager to close a position with reduce-only orders on both legs.\nThe position becomes closing; follow it with positions show. One that is already\nclosing takes no second close: the command fails and says for how long it has been.\nIt also fails, after asking, when the order guard's mode sends nothing.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID("positions close", rest)
	if err != nil {
		return err
	}
	held := a.closeHeldBack(ctx)
	raw, err := a.requestClose(ctx, id)
	if err != nil {
		return a.explainRefusedClose(ctx, id, err)
	}
	if a.asJSON {
		if err := a.emit(raw); err != nil {
			return err
		}
	} else {
		var p Position
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("read position: %w", err)
		}
		next := "It is closed when position-manager has closed both legs"
		if held != "" {
			next = "position-manager will put it back, still held"
		}
		a.printf("Close requested for position %s on %s, now %s. %s: %s\n",
			clean(p.ID), a.target, p.Status, next, a.command("positions show "+clean(p.ID)))
	}
	if held != "" {
		a.eprintf("gembo: %s: the position will not be closed\n", held)
		return errReported
	}
	return nil
}

func (a *app) requestClose(ctx context.Context, id string) (json.RawMessage, error) {
	return a.call(ctx, http.MethodPost, positionPath(id, "/close"), nil, nil)
}

// activeStatuses are the statuses of a position that still holds exposure or a
// request for it.
var activeStatuses = []PositionStatus{
	PositionStatusPending, PositionStatusOpening, PositionStatusOpen,
	PositionStatusPartiallyOpen, PositionStatusClosing,
}
