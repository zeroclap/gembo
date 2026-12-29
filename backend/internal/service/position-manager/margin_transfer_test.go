package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store/storetest"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// Margin transfers (issue #352): stored, sent once, looked for at the venue.

// askedTransfer stores a transfer of amount to p's long leg, as the API does,
// and returns the signal that asks for it.
func askedTransfer(tr *Trader, p *domain.Position, amount string) domain.PositionMarginSignal {
	m := tr.margins.(*storetest.MarginTransfers).Add(domain.MarginTransfer{
		UserID: p.UserID, PositionID: p.ID, Leg: "long", ExchangeID: p.LongExchangeID,
		CredentialID: p.LongCredentialID, Coin: "USDT", Amount: dec(amount), State: domain.MarginTransferRequested,
		RequestedAt: time.Now().UTC(),
	})
	return domain.PositionMarginSignal{PositionID: p.ID, TransferID: m.ID}
}

// marginWorld is an open position whose long leg's venue holds it.
func marginWorld() (*Trader, *mockPositionStore, venues, *domain.Position) {
	ps, v := newMockPositionStore(), newVenues()
	v.bybit.fetchedPosition = venueHolds("0.1")
	v.bybit.fetchedPosition.Collateral = dec("100")
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, openSettings())
	return tr, ps, v, p
}

func theTransfer(t *testing.T, tr *Trader) domain.MarginTransfer {
	t.Helper()
	all := tr.margins.(*storetest.MarginTransfers).All()
	if len(all) != 1 {
		t.Fatalf("%d transfers", len(all))
	}
	return all[0]
}

func marginKinds(ps *mockPositionStore) []domain.DealEventKind {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var out []domain.DealEventKind
	for _, e := range ps.events {
		out = append(out, e.Kind)
	}
	return out
}

func TestAMarginTransferIsMadeAndSeen(t *testing.T) {
	tr, ps, v, p := marginWorld()
	p.ErrorMessage = "margin transfer of 3 on the long leg failed: earlier"

	if err := tr.executeMargin(context.Background(), p.UserID, askedTransfer(tr, p, "5")); err != nil {
		t.Fatal(err)
	}
	m := theTransfer(t, tr)
	if m.State != domain.MarginTransferDone || m.FinishedAt == nil || m.SentAt == nil {
		t.Errorf("transfer = %+v", m)
	}
	if m.Before == nil || m.After == nil || !m.Before.Collateral.Equal(dec("100")) || !m.After.Collateral.Equal(dec("105")) {
		t.Errorf("read before %+v, after %+v", m.Before, m.After)
	}
	if got := v.received(); !slices.Equal(got, []string{"bybit transfer long 5"}) {
		t.Errorf("sent %v", got)
	}
	if got := marginKinds(ps); !slices.Equal(got, []domain.DealEventKind{domain.EventMarginDone}) {
		t.Errorf("events %v", got)
	}
	// An earlier failure on the leg is not left standing.
	if p.ErrorMessage != "" || p.Status != domain.PositionStatusOpen {
		t.Errorf("position %s says %q", p.Status, p.ErrorMessage)
	}
}

func TestALostReplyIsLookedForAndNeverSentAgain(t *testing.T) {
	lost := errors.New("context deadline exceeded")
	for name, applied := range map[string]bool{"the venue made it": true, "the venue did not": false} {
		t.Run(name, func(t *testing.T) {
			tr, ps, v, p := marginWorld()
			v.bybit.onTransfer = func(amount float64) error {
				if applied {
					v.bybit.addMargin(amount)
				}
				return lost
			}
			sig := askedTransfer(tr, p, "5")
			_ = tr.executeMargin(context.Background(), p.UserID, sig)
			// The signal again, and a restart, send nothing more.
			_ = tr.executeMargin(context.Background(), p.UserID, sig)
			tr.resolveMarginTransfers(context.Background(), tr.unfinishedTransfers(context.Background()))

			m := theTransfer(t, tr)
			want, kind := domain.MarginTransferUnknown, domain.EventMarginUnknown
			if applied {
				want, kind = domain.MarginTransferDone, domain.EventMarginDone
			}
			if m.State != want {
				t.Errorf("state = %s, want %s", m.State, want)
			}
			if got := v.received(); len(got) != 1 {
				t.Errorf("sent %v, want one call", got)
			}
			if got := marginKinds(ps); !slices.Equal(got, []domain.DealEventKind{kind}) {
				t.Errorf("events %v", got)
			}
			if !applied && !strings.Contains(p.ErrorMessage, domain.ChangeUnknownNote) {
				t.Errorf("position says %q", p.ErrorMessage)
			}
		})
	}
}

// A reply that says yes is not taken for the margin being there.
func TestAnAcceptedTransferTheVenueDoesNotShowIsUnknown(t *testing.T) {
	tr, _, v, p := marginWorld()
	v.bybit.onTransfer = func(float64) error { return nil }

	_ = tr.executeMargin(context.Background(), p.UserID, askedTransfer(tr, p, "5"))

	if m := theTransfer(t, tr); m.State != domain.MarginTransferUnknown || !strings.Contains(m.Error, "accepted") {
		t.Errorf("transfer = %s: %q", m.State, m.Error)
	}
}

func TestAVenueRefusalIsAFailure(t *testing.T) {
	tr, ps, v, p := marginWorld()
	v.bybit.onTransfer = func(float64) error { return &ccxt.Error{Type: "InsufficientFunds", Message: "not enough"} }

	_ = tr.executeMargin(context.Background(), p.UserID, askedTransfer(tr, p, "5"))

	m := theTransfer(t, tr)
	if m.State != domain.MarginTransferFailed || !strings.Contains(m.Error, "not enough") {
		t.Errorf("transfer = %s: %q", m.State, m.Error)
	}
	if got := marginKinds(ps); !slices.Equal(got, []domain.DealEventKind{domain.EventMarginFailed}) {
		t.Errorf("events %v", got)
	}
	if !strings.HasPrefix(p.ErrorMessage, "margin transfer of 5 on the long leg failed: ") {
		t.Errorf("position says %q", p.ErrorMessage)
	}
}

// A close asked for while a transfer is out stays asked for: the transfer writes
// no column of the position but its error message.
func TestACloseRequestedDuringATransferStands(t *testing.T) {
	tr, ps, v, p := marginWorld()
	v.bybit.onTransfer = func(amount float64) error {
		ps.mu.Lock()
		asked := *ps.positions[p.ID]
		asked.Status = domain.PositionStatusClosing
		ps.positions[p.ID] = &asked
		ps.mu.Unlock()
		v.bybit.addMargin(amount)
		return nil
	}

	if err := tr.executeMargin(context.Background(), p.UserID, askedTransfer(tr, p, "5")); err != nil {
		t.Fatal(err)
	}
	if got := ps.positions[p.ID].Status; got != domain.PositionStatusClosing {
		t.Errorf("status = %s, want closing", got)
	}
}

func TestATransferIsNotSentWhereItCannotBeSeen(t *testing.T) {
	for name, tc := range map[string]struct {
		arrange func(v venues, p *domain.Position)
		want    string
	}{
		"closing": {func(_ venues, p *domain.Position) { p.Status = domain.PositionStatusClosing }, "the position is closing"},
		"gone":    {func(v venues, _ *domain.Position) { v.bybit.fetchedPosition = nil }, "holds no position"},
	} {
		t.Run(name, func(t *testing.T) {
			tr, _, v, p := marginWorld()
			tc.arrange(v, p)

			_ = tr.executeMargin(context.Background(), p.UserID, askedTransfer(tr, p, "5"))

			m := theTransfer(t, tr)
			if m.State != domain.MarginTransferFailed || !strings.HasPrefix(m.Error, domain.MarginNotSentPrefix) ||
				!strings.Contains(m.Error, tc.want) {
				t.Errorf("transfer = %s: %q", m.State, m.Error)
			}
			if got := v.received(); len(got) != 0 {
				t.Errorf("sent %v", got)
			}
		})
	}
}

func TestARestartEndsWhatWasLeft(t *testing.T) {
	for name, tc := range map[string]struct {
		state   domain.MarginTransferState
		margin  string // on the venue's leg now; it was 100 before
		want    domain.MarginTransferState
		because string
	}{
		"never sent":      {domain.MarginTransferRequested, "100", domain.MarginTransferFailed, "restarted before it was sent"},
		"sent and there":  {domain.MarginTransferSending, "105", domain.MarginTransferDone, ""},
		"sent, not there": {domain.MarginTransferSending, "100", domain.MarginTransferUnknown, "restarted while it was being sent"},
	} {
		t.Run(name, func(t *testing.T) {
			tr, _, v, p := marginWorld()
			v.bybit.fetchedPosition.Collateral = dec(tc.margin)
			sig := askedTransfer(tr, p, "5")
			if tc.state == domain.MarginTransferSending {
				m := theTransfer(t, tr)
				m.Before = &domain.MarginFigures{Contracts: dec("0.1"), Collateral: dec("100")}
				if ok, err := tr.margins.StartMarginTransfer(context.Background(), &m); !ok || err != nil {
					t.Fatal(ok, err)
				}
			}

			tr.resolveMarginTransfers(context.Background(), tr.unfinishedTransfers(context.Background()))

			m := theTransfer(t, tr)
			if m.ID != sig.TransferID || m.State != tc.want || !strings.Contains(m.Error, tc.because) {
				t.Errorf("transfer = %s: %q", m.State, m.Error)
			}
			if got := v.received(); len(got) != 0 {
				t.Errorf("a restart sent %v", got)
			}
		})
	}
}

// A request is carried out off the executor, and a process that is stopping
// records what became of one it has sent before it returns.
func TestTheMarginLaneFinishesWhatItSent(t *testing.T) {
	tr, _, v, p := marginWorld()
	ctx, stop := context.WithCancel(context.Background())
	v.bybit.onTransfer = func(amount float64) error {
		stop()
		v.bybit.addMargin(amount)
		return nil
	}
	sig := askedTransfer(tr, p, "5")
	payload, err := json.Marshal(sig)
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan *goredis.Message, 1)
	ch <- &goredis.Message{Channel: rediskey.UserPositionMargin(p.UserID), Payload: string(payload)}

	if err := tr.serveMargin(ctx, ch); !errors.Is(err, context.Canceled) {
		t.Fatalf("serveMargin = %v", err)
	}
	if m := theTransfer(t, tr); m.State != domain.MarginTransferDone {
		t.Errorf("state = %s: %q", m.State, m.Error)
	}
}
