package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store"
)

// These tests are for issue #210: what each path leaves on the deal.

func switchOff(s *orderguard.Settings, p orderguard.Path) {
	switch p {
	case orderguard.PathAutoClose:
		s.Automatic.AutoClose = false
	case orderguard.PathRebalance:
		s.Automatic.Rebalance = false
	case orderguard.PathSpreadMonitor:
		s.Automatic.SpreadMonitor = false
	case orderguard.PathReconcile:
		s.Automatic.Reconcile = false
	case orderguard.PathArmedEntry:
		s.Automatic.ArmedEntry = false
	case orderguard.PathExitOrder:
		s.Automatic.ExitOrder = false
	case orderguard.PathMarginTopUp:
		s.Automatic.MarginTopUp = false
	case orderguard.PathMarginClose:
		s.Automatic.MarginClose = false
	default:
		panic("switchOff does not know the path " + string(p))
	}
}

func eventKinds(events []domain.DealEvent) []domain.DealEventKind {
	out := make([]domain.DealEventKind, len(events))
	for i, e := range events {
		out[i] = e.Kind
	}
	return out
}

// Every path leaves its events, under every mode, the kill switch, a user's
// pause, each of its switches and a stale feed.
func TestEveryOrderPathLeavesItsEvents(t *testing.T) {
	check := func(t *testing.T, path orderPath, got outcome, want []domain.DealEventKind) {
		t.Helper()
		want = slices.Concat(path.traced.noticed, want)
		if !slices.Equal(eventKinds(got.events), want) {
			t.Errorf("events %v, want %v", eventKinds(got.events), want)
		}
		for _, e := range got.events {
			// An event of a deal that waits has no position to name.
			named := e.PositionID != "" || (path.waits && e.DealID != "")
			if e.Actor.Kind == "" || !named || e.At.IsZero() || e.V != domain.DealEventVersion {
				t.Errorf("%s: actor %+v, position %q, at %v, v %d", e.Kind, e.Actor, e.PositionID, e.At, e.V)
			}
		}
	}
	stale := func(tr *Trader) { tr.feeds = staleFeeds(tr.logger) }
	for _, path := range orderPaths {
		for _, mode := range []orderguard.Mode{orderguard.ModeLive, orderguard.ModeDryRun, orderguard.ModeOff} {
			for _, halted := range []bool{false, true} {
				for _, feed := range []string{"current", "stale"} {
					t.Run(fmt.Sprintf("%s/%s/halted=%v/%s", path.name, mode, halted, feed), func(t *testing.T) {
						t.Parallel()
						settings := openSettings()
						settings.Mode = mode
						var tweaks []func(*Trader)
						if feed == "stale" {
							tweaks = append(tweaks, stale)
						}
						want := path.traced.sent
						switch {
						case feed == "stale" && path.streamFed:
							want = kinds(domain.EventFeedHeld, domain.EventFeedHeld)
							// A rule order says what holds it, the feed too.
							if path.arm != nil {
								want = append(want, domain.EventWorkHeld)
							}
						case mode != orderguard.ModeLive, halted && path.increases:
							want = path.traced.refused
						}
						check(t, path, runPath(t, path, settings, halted, tweaks...), want)
					})
				}
			}
		}
		t.Run(path.name+"/paused", func(t *testing.T) {
			t.Parallel()
			want := path.traced.sent
			if path.increases {
				want = path.traced.refused
			}
			check(t, path, runPath(t, path, openSettings(), false, paused("test-user-id")), want)
		})
		for _, off := range path.switches {
			t.Run(path.name+" without "+string(off), func(t *testing.T) {
				t.Parallel()
				settings := openSettings()
				switchOff(&settings, off)
				check(t, path, runPath(t, path, settings, false), path.traced.refused)
			})
		}
	}
}

// leakyVenue fails every call with an error that names a URL holding secrets, as
// a CCXT error of a private call does.
type leakyVenue struct {
	*mockTradingExchange
	err error
}

const leaked = `Post "https://api.example.test/v5/order?signature=SECRETSIGNATURE&apiKey=SECRETAPIKEY": context deadline exceeded (wss://stream.example.test/ws/SECRETLISTENKEY)`

func (v leakyVenue) CreateMarketOrder(context.Context, string, domain.OrderSide, float64, string) (*domain.ExchangeOrder, error) {
	return nil, v.err
}

func (v leakyVenue) CloseMarketOrder(context.Context, string, domain.OrderSide, float64, string) (*domain.ExchangeOrder, error) {
	return nil, v.err
}

func (v leakyVenue) FetchOrderByClientID(context.Context, string, string) (*domain.ExchangeOrder, error) {
	return nil, errors.New(leaked)
}

func (v leakyVenue) SetMarginMode(context.Context, string, string, int) error { return v.err }

func (v leakyVenue) TransferIsolatedMargin(context.Context, string, domain.PositionSide, float64) error {
	return v.err
}

// No event of any path holds a secret, whether a venue refuses an order or
// cannot say what became of it.
func TestNoEventHoldsASecret(t *testing.T) {
	failures := map[string]error{
		"refused": fmt.Errorf("%s: %w", leaked, base.ErrOrderRejected),
		"unknown": errors.New(leaked),
	}
	seen := map[domain.DealEventKind]bool{}
	for name, failure := range failures {
		for _, path := range orderPaths {
			t.Run(name+"/"+path.name, func(t *testing.T) {
				got := runPath(t, path, openSettings(), false, func(tr *Trader) {
					reg := base.NewPrivateExchangeRegistry()
					for _, id := range []string{"bybit", "okx"} {
						old, err := tr.registry.Get(id)
						if err != nil {
							t.Fatal(err)
						}
						reg.Register(leakyVenue{old.(*mockTradingExchange), failure})
					}
					tr.registry = reg
				})
				for _, e := range got.events {
					seen[e.Kind] = true
					b, err := json.Marshal(e)
					if err != nil {
						t.Fatal(err)
					}
					if strings.Contains(string(b), "SECRET") {
						t.Errorf("%s holds a secret: %s", e.Kind, b)
					}
				}
			})
		}
	}
	// Without this the test could pass because nothing that carries an error is
	// reached.
	for _, k := range []domain.DealEventKind{domain.EventFailed, domain.EventCloseFailed, domain.EventOrderUnknown,
		domain.EventSizeFailed, domain.EventMarginFailed} {
		if !seen[k] {
			t.Errorf("no %s event was made", k)
		}
	}
}

// A path held on every check is written when it is first held and when it is
// released, and after a restart the first hold is written again.
func TestAFeedHoldIsRecordedOnEachChange(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, openSettings())
	ctx := context.Background()
	check := func(tr *Trader, times int) {
		for range times {
			tr.feedReady(ctx, p, orderguard.PathSpreadMonitor)
		}
	}
	held := kinds(domain.EventFeedHeld, domain.EventFeedHeld)
	released := kinds(domain.EventFeedReleased, domain.EventFeedReleased)

	check(tr, 3) // current from the start: nothing to say
	if got := ps.kinds(); len(got) != 0 {
		t.Fatalf("events %v before any hold", got)
	}
	tr.feeds = staleFeeds(tr.logger)
	check(tr, 5)
	if got := ps.kinds(); !slices.Equal(got, held) {
		t.Fatalf("events %v after five held checks, want %v", got, held)
	}
	tr.feeds = currentFeeds(tr.logger)
	check(tr, 5)
	if got := ps.kinds(); !slices.Equal(got, append(held, released...)) {
		t.Fatalf("events %v after release, want %v", got, append(held, released...))
	}

	restarted, _ := guardedTrader(ps, v, openSettings())
	restarted.feeds = staleFeeds(restarted.logger)
	tr.feeds = staleFeeds(tr.logger)
	check(tr, 1)
	check(restarted, 3)
	want := append(append(append(slices.Clone(held), released...), held...), held...)
	if got := ps.kinds(); !slices.Equal(got, want) {
		t.Fatalf("events %v after a restart, want %v", got, want)
	}
	var payload domain.FeedEvent
	if err := json.Unmarshal(ps.events[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Path != string(orderguard.PathSpreadMonitor) || payload.Venue != "bybit" {
		t.Errorf("held %+v", payload)
	}
}

// A portion that the max impact stops is on the deal with why, and so is what
// was filled before it.
func TestAStoppedStepIsRecorded(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	p := pendingPosition("stepped", domain.SizeTypeQuantity, "0.02", "0.01", 2)
	p.PriceMin, p.PriceMax = dec("1"), dec("2") // every quote is out of it
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, openSettings())
	ms := newMockMarketStore()
	ms.setMarket(domain.Market{ExchangeID: "bybit", Symbol: limitsSymbol, ContractSize: dec("1"), AmountStep: dec("0.001")})
	ms.setMarket(domain.Market{ExchangeID: "okx", Symbol: limitsSymbol, ContractSize: dec("1"), AmountStep: dec("0.001")})
	ms.setPrice("bybit", limitsSymbol, dec("50000"))
	ms.setPrice("okx", limitsSymbol, dec("50000"))
	tr.marketStore = ms

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); err == nil {
		t.Fatal("expected the open to stop")
	}
	want := kinds(domain.EventOpening, domain.EventStep, domain.EventNotSent, domain.EventFailed)
	if got := ps.kinds(); !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	var step domain.StepEvent
	var notSent domain.NotSentEvent
	if err := errors.Join(json.Unmarshal(ps.events[1].Payload, &step), json.Unmarshal(ps.events[2].Payload, &notSent)); err != nil {
		t.Fatal(err)
	}
	if step.N != 1 || step.Outcome != domain.StepStopped || step.StopReason != domain.StopReasonPriceExceeded {
		t.Errorf("step %+v", step)
	}
	if notSent.Rule != domain.RulePriceExceeded || notSent.What != "step 1" || notSent.Detail == "" {
		t.Errorf("not sent %+v", notSent)
	}
}

// failingWrites keeps the events of each write that leaves a position failed.
type failingWrites struct {
	store.PositionStore
	writes *[][]domain.DealEventKind
}

func (s failingWrites) UpdatePosition(ctx context.Context, p *domain.Position, events ...domain.DealEvent) error {
	if p.Status == domain.PositionStatusFailed {
		*s.writes = append(*s.writes, eventKinds(events))
	}
	return s.PositionStore.UpdatePosition(ctx, p, events...)
}

// The store ends a deal as refused when the write that fails its position holds
// a not_sent event and no rollback (issue #215), so an open the guard refuses
// has to fail in one such write.
func TestAnOpenTheGuardRefusesFailsWithItsNotSentEvent(t *testing.T) {
	refusals := map[string]func(*orderguard.Settings) (halted bool){
		"off":         func(s *orderguard.Settings) bool { s.Mode = orderguard.ModeOff; return false },
		"dry run":     func(s *orderguard.Settings) bool { s.Mode = orderguard.ModeDryRun; return false },
		"kill switch": func(*orderguard.Settings) bool { return true },
	}
	opens := 0
	for _, path := range orderPaths {
		if path.name != "open" && path.name != "stepped open" {
			continue
		}
		opens++
		for name, refuse := range refusals {
			t.Run(path.name+"/"+name, func(t *testing.T) {
				settings := openSettings()
				halted := refuse(&settings)
				var writes [][]domain.DealEventKind

				runPath(t, path, settings, halted, func(tr *Trader) {
					tr.store = failingWrites{PositionStore: tr.store, writes: &writes}
				})

				if len(writes) != 1 || !slices.Contains(writes[0], domain.EventNotSent) ||
					slices.Contains(writes[0], domain.EventRollback) {
					t.Errorf("writes of the failed position: %v", writes)
				}
			})
		}
	}
	if opens != 2 {
		t.Fatalf("%d opens in orderPaths, want 2", opens)
	}
}
