package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// byGembo is a leg that position-manager closed by itself.
const byGembo = "gembo"

// gemboDriver is what the probe asks of Gembo, all of it through the built
// gembo binary, as cmd/e2e-private does.
type gemboDriver interface {
	Open(ctx context.Context, req e2eprivate.OpenRequest) (domain.Position, error)
	Wait(ctx context.Context, id string, want domain.PositionStatus, timeout time.Duration) (domain.Position, error)
	Show(ctx context.Context, id string) (domain.Position, []domain.ExchangeOrder, error)
	Deal(ctx context.Context, id string) (domain.DealTrace, error)
	Close(ctx context.Context, id string) error
}

type stack struct {
	gembo gemboDriver
	logs  func() string
	stop  func()
}

type stackStarter func(ctx context.Context, o options, configPath string, creds []domain.ExchangeCredential) (stack, error)

// startStack starts every service on throwaway Redis and Postgres, with the
// keys stored the way an operator stores them.
func startStack(ctx context.Context, o options, configPath string, creds []domain.ExchangeCredential) (stack, error) {
	if o.binDir == "" {
		return stack{}, errors.New("gembo needs -bin-dir (run.sh sets it)")
	}
	var venues []string
	for _, c := range creds {
		venues = append(venues, c.ExchangeID)
	}
	s, err := e2eprivate.StartStack(ctx, e2eprivate.StackConfig{
		BinDir: o.binDir, ConfigPath: configPath, Exchanges: venues, PostgresBin: o.pgBin,
	})
	if err != nil {
		return stack{}, err
	}
	g, api := s.Gembo(), e2eprivate.NewHTTPAPI(s.APIURL)
	if err := e2eprivate.SetUp(ctx, g, api, s.Email, s.Password, creds); err != nil {
		s.Stop()
		return stack{}, err
	}
	if err := s.StartOrderServices(); err != nil {
		s.Stop()
		return stack{}, err
	}
	return stack{gembo: g, logs: func() string { return s.LogTail(500) }, stop: s.Stop}, nil
}

var (
	leverageCap = regexp.MustCompile(`(?m)^(\s*max_leverage:\s*)\d+`)
	orderCap    = regexp.MustCompile(`(?m)^(\s*max_order_notional_usd:\s*)"\d+"`)
)

// raisedConfig writes a copy of the config whose only changes are the ci
// leverage cap and the order cap, which is the probe's own limit, and checks that
// it loads with both.
func raisedConfig(path, dir string, leverage int) (string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the config: %w", err)
	}
	if n := len(leverageCap.FindAll(body, -1)); n != 1 {
		return "", fmt.Errorf("%s states max_leverage %d times, expected once (the ci caps)", path, n)
	}
	if n := len(orderCap.FindAll(body, -1)); n != 1 {
		return "", fmt.Errorf("%s states max_order_notional_usd %d times, expected once (the ci caps)", path, n)
	}
	body = orderCap.ReplaceAll(body, fmt.Appendf(nil, `${1}"%d"`, maxLegNotionalUSD))
	out := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(out, leverageCap.ReplaceAll(body, fmt.Appendf(nil, "${1}%d", leverage)), 0o600); err != nil {
		return "", fmt.Errorf("write the config: %w", err)
	}
	cfg, err := config.Load(out)
	if err != nil {
		return "", fmt.Errorf("the changed config: %w", err)
	}
	caps := cfg.OrderGuard.Caps[config.EnvCI]
	if caps.MaxLeverage != leverage || caps.MaxOrderNotional.GreaterThan(decimal.NewFromInt(maxLegNotionalUSD)) {
		return "", fmt.Errorf("the changed config has a leverage cap of %d and an order cap of $%s", caps.MaxLeverage, caps.MaxOrderNotional)
	}
	return out, nil
}

// pairQuantity is one quantity, in base units, that both venues take.
func pairQuantity(plans []legPlan, steps []decimal.Decimal) (decimal.Decimal, error) {
	step, want := decimal.Zero, decimal.Zero
	for i, p := range plans {
		step, want = decimal.Max(step, steps[i]), decimal.Max(want, p.baseQty())
	}
	qty := want.Div(step).Ceil().Mul(step)
	for i, p := range plans {
		if !qty.Mod(steps[i]).IsZero() {
			return qty, fmt.Errorf("%s does not take %s base units in steps of %s: pick another -symbol", p.Venue, qty, steps[i])
		}
		if n := qty.Mul(p.Price); n.GreaterThan(decimal.NewFromInt(maxLegNotionalUSD)) {
			return qty, fmt.Errorf("%s: the smallest pair is worth $%s a leg, over the $%d limit: pick a cheaper -symbol",
				p.Venue, n.StringFixed(2), maxLegNotionalUSD)
		}
	}
	return qty, nil
}

type gemboReport struct {
	Position domain.Position   `json:"position"`
	Deal     *domain.DealTrace `json:"deal,omitempty"`
	Findings []string          `json:"findings"`
}

func (a *app) throughGembo(ctx context.Context, creds map[string]domain.ExchangeCredential) error {
	runID := "gembo-" + time.Now().UTC().Format("20060102-150405")

	var legs []*legState
	var plans []legPlan
	var steps []decimal.Decimal
	for _, spec := range a.o.legs {
		m, price, err := a.market(ctx, spec.Venue)
		if err != nil {
			return err
		}
		plan, err := sizeLeg(spec, m, price)
		if err != nil {
			return err
		}
		plans, steps = append(plans, plan), append(steps, m.AmountStep.Mul(m.ContractSize))
	}
	qty, err := pairQuantity(plans, steps)
	if err != nil {
		return err
	}
	for i, plan := range plans {
		plan.Contracts = qty.Div(plan.ContractSize)
		plan.Notional = qty.Mul(plan.Price)
		// Close-only: these adapters read, and close what is left at the end.
		v, rec, err := a.private(creds[a.o.legs[i].Venue], orderguard.NewCloseOnly(config.EnvCI))
		if err != nil {
			return err
		}
		margin := plan.Notional.Div(decimal.NewFromInt(int64(a.o.leverage)))
		if err := checkAccount(ctx, plan.Venue, v, a.o.maxWallet, margin); err != nil {
			return err
		}
		a.describe(plan)
		legs = append(legs, &legState{plan: plan, v: v, rec: rec})
	}
	if !a.confirm("Gembo opens this pair; it stays until a venue liquidates a leg, which Gembo should notice and close the other.") {
		return errors.New("not confirmed; nothing was sent")
	}

	dir, err := os.MkdirTemp("", "liquidation-probe-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cfgPath, err := raisedConfig(a.o.config, dir, a.o.leverage)
	if err != nil {
		return err
	}
	list := make([]domain.ExchangeCredential, 0, len(legs))
	req := e2eprivate.OpenRequest{Symbol: a.o.symbol, Quantity: qty, Leverage: a.o.leverage}
	for _, leg := range legs {
		list = append(list, creds[leg.plan.Venue])
		if leg.plan.Side == domain.PositionSideLong {
			req.Long = leg.plan.Venue
		} else {
			req.Short = leg.plan.Venue
		}
	}
	a.printf("starting Gembo")
	start := a.startStack
	if start == nil {
		start = startStack
	}
	s, err := start(ctx, a.o, cfgPath, list)
	if err != nil {
		return fmt.Errorf("start Gembo: %w", err)
	}
	defer s.stop()

	opened := time.Now().UTC()
	pos, runErr := a.openThroughGembo(ctx, s.gembo, req)
	ended := "the open failed"
	if runErr == nil {
		for _, leg := range legs {
			leg.sent, leg.openedAt = true, opened
			if err := a.verify(ctx, leg); err != nil {
				runErr = fmt.Errorf("%s: %w", leg.plan.Venue, err)
				break
			}
			leg.opened = true
			a.printf("%s %s open: entry %s, liquidation %s (%s%% away)", leg.plan.Venue, leg.plan.Side,
				leg.last.EntryPrice, leg.last.LiquidationPrice, distance(leg.last.EntryPrice, leg.last.LiquidationPrice))
		}
	}
	if runErr == nil {
		ended = a.watch(ctx, legs)
		a.printf("watching ended: %s", ended)
	}

	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	report := gemboReport{}
	gone := slices.ContainsFunc(legs, func(l *legState) bool { return l.gone })
	if pos.ID != "" && gone {
		a.printf("waiting for Gembo to say what it saw")
		report.Position = a.awaitGembo(cctx, s.gembo, pos.ID)
	}
	if pos.ID != "" {
		if now, _, err := s.gembo.Show(cctx, pos.ID); err == nil {
			report.Position = now
		}
	}
	if gone {
		report.Findings = findings(report.Position)
	}
	// Whatever Gembo left open is closed, by it first and then at the venue.
	if pos.ID != "" && report.Position.Status != domain.PositionStatusClosed && report.Position.Status != domain.PositionStatusFailed {
		if err := s.gembo.Close(cctx, pos.ID); err != nil {
			a.printf("gembo could not close the position: %v", err)
		} else if _, err := s.gembo.Wait(cctx, pos.ID, domain.PositionStatusClosed, time.Minute); err != nil {
			a.printf("gembo did not report it closed: %v", err)
		}
	}
	var reports []legReport
	for _, leg := range legs {
		closed, err := a.closeLeg(cctx, leg.plan.Venue, leg.v, runID)
		runErr = errors.Join(runErr, err)
		if !leg.sent {
			continue
		}
		// A leg that is gone is not the venue's for that: position-manager
		// closes the other leg of a pair within a second, and the probe sees
		// both gone. The venue took it if Gembo says so, or if its trades are
		// marked, which the verdict then reports as a close by Gembo that is.
		switch {
		case leg.gone && liquidationRecorded(report.Position, leg):
			leg.closedBy = byVenue
		case closed:
			leg.closedBy = byProbe
		default:
			leg.closedBy = byGembo
		}
		reports = append(reports, a.collect(cctx, leg))
	}
	if pos.ID != "" {
		if d, err := s.gembo.Deal(cctx, pos.ID); err == nil {
			report.Deal = &d
			if gone && !slices.ContainsFunc(d.Events, func(e domain.DealEvent) bool { return e.Kind == domain.EventLiquidation }) {
				report.Findings = append(report.Findings, "WRONG: the deal has no "+string(domain.EventLiquidation)+" event")
			}
		} else {
			a.printf("cannot read the deal: %v", err)
		}
	}

	var notes []string
	for _, f := range report.Findings {
		notes = append(notes, "gembo: "+f)
	}
	if len(reports) > 0 {
		if err := a.write(runID, ended, reports, creds, notes...); err != nil {
			return errors.Join(runErr, err)
		}
	}
	out := filepath.Join(a.o.outDir, runID)
	if err := os.MkdirAll(out, 0o755); err != nil {
		return errors.Join(runErr, err)
	}
	if err := writeJSON(filepath.Join(out, "gembo-report.json"), report, creds); err != nil {
		runErr = errors.Join(runErr, err)
	}
	logs := []byte(s.logs())
	if err := noSecrets(logs, creds); err == nil {
		runErr = errors.Join(runErr, os.WriteFile(filepath.Join(out, "services.log"), logs, 0o644))
	}
	if len(report.Findings) > 0 {
		a.printf("Gembo:\n  %s", strings.Join(report.Findings, "\n  "))
	}
	return runErr
}

// openThroughGembo asks again only while it is the preflight that fails, which
// makes no position and sends nothing: just after the start the services have
// no markets or prices yet.
func (a *app) openThroughGembo(ctx context.Context, g gemboDriver, req e2eprivate.OpenRequest) (domain.Position, error) {
	var pos domain.Position
	var err error
	for range 40 {
		pos, err = g.Open(ctx, req)
		if err == nil || pos.ID != "" || !strings.Contains(err.Error(), "preflight") {
			break
		}
		if !sleep(ctx, a.timing.poll) {
			return pos, ctx.Err()
		}
	}
	if err != nil {
		return pos, fmt.Errorf("open through gembo: %w", err)
	}
	if _, err := g.Wait(ctx, pos.ID, domain.PositionStatusOpen, 2*time.Minute); err != nil {
		if now, _, serr := g.Show(ctx, pos.ID); serr == nil && now.ErrorMessage != "" {
			err = fmt.Errorf("%w: %s", err, now.ErrorMessage)
		}
		return pos, fmt.Errorf("the position did not become open: %w", err)
	}
	return pos, nil
}

// awaitGembo reads the position until it records what the venue took and is
// closed, or time runs out: the fills are read seconds after the leg goes.
func (a *app) awaitGembo(ctx context.Context, g gemboDriver, id string) domain.Position {
	var last domain.Position
	for deadline := time.Now().Add(a.timing.fillWait * 2); ; {
		if p, _, err := g.Show(ctx, id); err == nil {
			last = p
			if len(p.Liquidations) > 0 && p.Status == domain.PositionStatusClosed {
				return last
			}
		}
		if time.Now().After(deadline) || !sleep(ctx, a.timing.poll) {
			return last
		}
	}
}

// liquidationRecorded says whether the position records a liquidation of the leg.
func liquidationRecorded(p domain.Position, leg *legState) bool {
	return slices.ContainsFunc(p.Liquidations, func(l domain.LegLiquidation) bool { return l.Leg == string(leg.plan.Side) })
}

// findings is what Gembo recorded, after a venue took a leg, against what it
// should have.
func findings(p domain.Position) []string {
	var out []string
	if len(p.Liquidations) == 0 {
		out = append(out, "WRONG: the position records no liquidation")
	}
	for _, l := range p.Liquidations {
		out = append(out, fmt.Sprintf("OK: the position records a %s of the %s leg (whole: %t)", l.Kind, l.Leg, l.Whole))
	}
	if p.CloseReason != domain.CloseReasonLiquidated {
		out = append(out, fmt.Sprintf("WRONG: the close reason is %q, not %q", p.CloseReason, domain.CloseReasonLiquidated))
	} else {
		out = append(out, "OK: the close reason is liquidated")
	}
	if p.Status != domain.PositionStatusClosed {
		out = append(out, fmt.Sprintf("WRONG: auto-close left the position %s", p.Status))
	} else {
		out = append(out, "OK: the other leg was closed")
	}
	return out
}
