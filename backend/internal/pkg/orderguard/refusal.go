package orderguard

import (
	"errors"
	"fmt"
)

// Rule names what refused a call.
type Rule string

// Rules. Each cap is named after its configuration key.
const (
	RuleReadOnly         Rule = "read_only"
	RuleModeOff          Rule = "mode_off"
	RuleDryRun           Rule = "dry_run"
	RulePathUnknown      Rule = "path_unknown"
	RulePathOff          Rule = "path_off"
	RuleKillSwitch       Rule = "kill_switch"
	RuleTradingPaused    Rule = "trading_paused"
	RuleCapNotSet        Rule = "cap_not_set"
	RuleOrderNotional    Rule = "max_order_notional_usd"
	RuleLegNotional      Rule = "max_leg_notional_usd"
	RuleVenueGross       Rule = "max_venue_gross_notional_usd"
	RuleOpenPositions    Rule = "max_open_positions"
	RuleLeverage         Rule = "max_leverage"
	RuleDailyLoss        Rule = "max_daily_realized_loss_usd"
	RuleNoPrice          Rule = "no_price"
	RuleStateUnavailable Rule = "state_unavailable"
	RuleNotApproved      Rule = "not_approved"
	RuleMarginRemoval    Rule = "margin_removal"
	// The caps of automatic margin top-ups, under margin_topup in a profile.
	RuleTopUpTransfer   Rule = "margin_topup.max_transfer_usd"
	RuleTopUpLegDay     Rule = "margin_topup.max_leg_day_usd"
	RuleTopUpAccountDay Rule = "margin_topup.max_account_day_usd"
	RuleTopUpReserve    Rule = "margin_topup.reserve_usd"
)

// Refusal is why the guard sent nothing: the rule, and the numbers it was
// judged on that the user whose request it is may read.
type Refusal struct {
	Rule   Rule
	Detail string
}

func (r *Refusal) Error() string {
	return fmt.Sprintf("order guard refused (%s): %s", r.Rule, r.Detail)
}

func refuse(rule Rule, format string, args ...any) error {
	return &Refusal{Rule: rule, Detail: fmt.Sprintf(format, args...)}
}

// AsRefusal returns the Refusal in err's chain. A refused call was not sent, so
// a caller must not treat it as a venue's failure.
func AsRefusal(err error) (*Refusal, bool) {
	var r *Refusal
	ok := errors.As(err, &r)
	return r, ok
}

// IsDryRun reports whether the call passed every check and was held back only
// because the mode is dry_run.
func IsDryRun(err error) bool {
	r, ok := AsRefusal(err)
	return ok && r.Rule == RuleDryRun
}
