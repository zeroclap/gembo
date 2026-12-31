package moves

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var start = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func account(id, venue, uid, parent string) domain.VenueAccount {
	return domain.VenueAccount{ID: id, ExchangeID: venue, VenueUID: uid, ParentUID: parent, Label: id}
}

func keys(ids ...string) func(string) bool {
	return func(id string) bool { return slices.Contains(ids, id) }
}

func TestWhoseKeySendsAStep(t *testing.T) {
	for _, venue := range []string{"bybit", "okx", "binance"} {
		master, sub, other := account("m", venue, "1", ""), account("s", venue, "2", "1"), account("o", venue, "3", "9")
		for name, c := range map[string]struct {
			kind     domain.TransferStepKind
			from, to domain.VenueAccount
			has      []string
			key      string
			byMaster bool
		}{
			"a wallet step is its own key's":          {domain.TransferStepWallet, sub, sub, []string{"s", "m"}, "s", false},
			"a wallet step without one":               {domain.TransferStepWallet, sub, sub, []string{"m"}, "", false},
			"to a sub-account is the master's":        {domain.TransferStepAccount, master, sub, []string{"s", "m"}, "m", true},
			"to a sub-account without it":             {domain.TransferStepAccount, master, sub, []string{"s"}, "", false},
			"from a sub-account with the master's":    {domain.TransferStepAccount, sub, master, []string{"m"}, "m", true},
			"between two that are not master and sub": {domain.TransferStepAccount, sub, other, []string{"s", "o", "m"}, "", false},
		} {
			key, byMaster, err := Sender(c.kind, Ends{From: c.from, To: c.to}, keys(c.has...))
			if key != c.key || byMaster != c.byMaster || (err == nil) != (c.key != "") {
				t.Errorf("%s, %s: %q %v %v", venue, name, key, byMaster, err)
			}
		}
		// Towards the master the sub-account's own key is the least powerful one,
		// except at Binance, where it would have to be able to trade.
		want := "s"
		if venue == "binance" {
			want = "m"
		}
		if key, _, err := Sender(domain.TransferStepAccount, Ends{From: sub, To: master}, keys("s", "m")); err != nil || key != want {
			t.Errorf("%s: a sub-account towards its master = %q %v, want %q", venue, key, err, want)
		}
	}
}

func TestSendStepsNameEveryMissingKeyOnce(t *testing.T) {
	master, a, b := account("m", "bybit", "1", ""), account("a", "bybit", "2", "1"), account("b", "bybit", "3", "1")
	byID := map[string]domain.VenueAccount{"m": master, "a": a, "b": b}
	plan := []domain.TransferStep{
		{N: 1, Kind: domain.TransferStepAccount, From: domain.TransferEnd{AccountID: "a"}, To: domain.TransferEnd{AccountID: "m"}, Amount: dec("5")},
		{N: 2, Kind: domain.TransferStepAccount, From: domain.TransferEnd{AccountID: "m"}, To: domain.TransferEnd{AccountID: "b"}, Amount: dec("5")},
	}
	steps, err := SendSteps(plan, byID, keys())
	var missing MissingKey
	if len(steps) != 2 || !errors.As(err, &missing) || strings.Count(err.Error(), "add a transfer key") != 1 {
		t.Fatalf("steps %+v, %v", steps, err)
	}
	steps, err = SendSteps(plan, byID, keys("a", "m"))
	if err != nil || steps[0].KeyAccountID != "a" || steps[1].KeyAccountID != "m" || steps[1].State != domain.SendPlanned {
		t.Fatalf("steps %+v, %v", steps, err)
	}
	for _, kind := range []domain.TransferStepKind{domain.TransferStepChain, domain.TransferStepBridge} {
		if _, err := SendSteps([]domain.TransferStep{{N: 1, Kind: kind, From: domain.TransferEnd{AccountID: "a"}, To: domain.TransferEnd{AccountID: "m"}}},
			byID, keys("a", "m")); err == nil {
			t.Errorf("a %s step is sent", kind)
		}
	}
}

func TestTheCallOfAStep(t *testing.T) {
	master, sub := account("m", "binance", "1", ""), account("s", "binance", "2", "1")
	sub.VenueName = "desk@example.com"
	call := Call(domain.SendStep{Kind: domain.TransferStepAccount, Amount: dec("5"), KeyAccountID: "m", ClientID: "c"}, "USDT", Ends{From: sub, To: master})
	if call.FromUID != "2" || call.ToUID != "1" || !call.ByMaster || call.FromMaster || !call.ToMaster || call.FromName != "desk@example.com" || call.ToName != "" {
		t.Errorf("call = %+v", call)
	}
}

// move is a transfer Gembo sends in two steps, confirmed at start.
func move() domain.Transfer {
	t := domain.Transfer{ID: "t", UserID: "u", Coin: "USDT", Amount: dec("5"), Status: domain.TransferWaiting,
		From: domain.TransferEnd{AccountID: "a"}, To: domain.TransferEnd{AccountID: "b"},
		Steps: []domain.TransferStep{{N: 1, Status: domain.StepPlanned}, {N: 2, Status: domain.StepPlanned}},
		Send: &domain.Send{Steps: []domain.SendStep{
			{N: 1, FromAccountID: "a", ToAccountID: "m", Amount: dec("5"), State: domain.SendPlanned},
			{N: 2, FromAccountID: "m", ToAccountID: "b", Amount: dec("5"), State: domain.SendPlanned},
		}}}
	Approve(&t, start)
	return t
}

func claim(t *domain.Transfer, n int) {
	s := Step(t, n)
	at := start
	s.State, s.ClaimedAt, s.ClientID = domain.SendSubmitting, &at, "id"
	t.Send.State, t.Send.ReservedAt = domain.SendSending, &at
}

func TestAMoveIsDoneWhenEveryStepArrived(t *testing.T) {
	m := move()
	if next := Next(m); next == nil || next.N != 1 {
		t.Fatalf("next = %+v", next)
	}
	claim(&m, 1)
	if Next(m) != nil || !InFlight(m) || !Moved(m) {
		t.Fatalf("a claimed step: next %+v", Next(m))
	}
	Apply(&m, 1, Outcome{State: domain.SendSubmitted, VenueID: "v1"}, start)
	if m.Status != domain.TransferSent || m.Steps[0].Status != domain.StepSent || m.SentAt == nil {
		t.Fatalf("sent: %+v", m)
	}
	Apply(&m, 1, Outcome{State: domain.SendCredited}, start)
	if m.Steps[0].Status != domain.StepCredited || m.Status != domain.TransferSent || InFlight(m) || Next(m).N != 2 {
		t.Fatalf("one arrived: %+v", m)
	}
	// What arrived stays so.
	Apply(&m, 1, Outcome{State: domain.SendFailed}, start)
	if Step(&m, 1).State != domain.SendCredited {
		t.Fatalf("an arrived step failed: %+v", m.Send.Steps[0])
	}
	claim(&m, 2)
	Apply(&m, 2, Outcome{State: domain.SendCredited}, start)
	if m.Status != domain.TransferCredited || m.Send.State != domain.SendDone || m.Arrived.Decimal.String() != "5" || !m.ActualFee.Valid ||
		!m.ActualFee.Decimal.IsZero() || m.Proof != ProofVenue || len(m.Send.Notes) != 1 {
		t.Fatalf("done: %+v notes %d", m, len(m.Send.Notes))
	}
	if err := Resumable(m); err == nil {
		t.Error("a done move is continued")
	}
	if err := Cancel(&m, start); err == nil {
		t.Error("a done move is cancelled")
	}
}

func TestAFailedStepStopsAndIsAnotherCallWhenContinued(t *testing.T) {
	m := move()
	claim(&m, 1)
	Apply(&m, 1, Outcome{State: domain.SendFailed, Reason: ReasonVenueRefused}, start)
	if m.Send.State != domain.SendStopped || m.Send.Reason != ReasonVenueRefused || m.Status != domain.TransferWaiting || len(m.Send.Notes) != 1 {
		t.Fatalf("failed: %+v", m.Send)
	}
	if err := Resumable(m); err != nil {
		t.Fatal(err)
	}
	Resume(&m)
	if s := Step(&m, 1); s.State != domain.SendPlanned || s.ClientID != "" || s.VenueID != "" || s.ClaimedAt != nil {
		t.Fatalf("resumed: %+v", s)
	}
}

func TestAnUnknownStepWaitsForTheOperator(t *testing.T) {
	unknown := func() domain.Transfer {
		m := move()
		claim(&m, 1)
		Apply(&m, 1, Outcome{State: domain.SendUnknown, Reason: ReasonUnknown}, start)
		return m
	}
	m := unknown()
	if Next(m) != nil || !InFlight(m) || len(m.Send.Notes) != 1 {
		t.Fatalf("unknown: %+v", m.Send)
	}
	if err := Resumable(m); !errors.Is(err, ErrState) {
		t.Errorf("an unknown move is continued: %v", err)
	}
	if err := Cancel(&m, start); !errors.Is(err, ErrState) {
		t.Errorf("an unknown move is cancelled: %v", err)
	}
	if err := Resolve(&m, 2, true, start); !errors.Is(err, ErrState) {
		t.Errorf("a planned step is resolved: %v", err)
	}

	sent := unknown()
	if err := Resolve(&sent, 1, true, start); err != nil {
		t.Fatal(err)
	}
	if s := Step(&sent, 1); s.State != domain.SendCredited || s.Proof != ProofOperator || sent.Send.State != domain.SendStopped {
		t.Fatalf("resolved as made: %+v %+v", s, sent.Send)
	}

	notSent := unknown()
	if err := Resolve(&notSent, 1, false, start); err != nil {
		t.Fatal(err)
	}
	// The same call with the same id: a venue that did make it refuses another.
	if s := Step(&notSent, 1); s.State != domain.SendPlanned || s.ClientID != "id" || notSent.Send.State != domain.SendStopped ||
		notSent.Status != domain.TransferWaiting || notSent.SentAt != nil {
		t.Fatalf("resolved as not made: %+v %+v", s, notSent)
	}
}

func TestWhatCountsAgainstTheCaps(t *testing.T) {
	with := func(id, destination string, amount string, state domain.SendStepState, reserved time.Time) domain.Transfer {
		m := move()
		m.ID, m.To.AccountID, m.Amount = id, destination, dec(amount)
		m.Send.Steps[0].State, m.Send.ReservedAt = state, &reserved
		return m
	}
	now := start
	all := []domain.Transfer{
		with("a", "x", "1", domain.SendCredited, now),
		with("b", "y", "2", domain.SendUnknown, now),
		with("c", "x", "4", domain.SendFailed, now),
		with("d", "x", "8", domain.SendCredited, now.Add(-24*time.Hour)),
		with("e", "x", "16", domain.SendPlanned, now),
	}
	u := Usage(all, "USDT", "x", "", now)
	// The one that may or may not have left counts, the refused one does not.
	if u.Day.String() != "3" || u.DestinationDay.String() != "1" || u.InTransit.String() != "2" {
		t.Errorf("usage = %+v", u)
	}
	if u := Usage(all, "USDT", "x", "b", now); u.Day.String() != "1" || !u.InTransit.IsZero() {
		t.Errorf("without b = %+v", u)
	}
	if u := Usage(all, "BTC", "x", "", now); !u.Day.IsZero() {
		t.Errorf("another coin = %+v", u)
	}
	if !SourceBusy(all, "a") || SourceBusy(all, "m") {
		t.Error("which account has a step on its way")
	}
}

func TestAWalletKeepsWhatItsAccountNeeds(t *testing.T) {
	a := account("a", "bybit", "1", "")
	at := start
	wallet := func(name, total string, free string) domain.Wallet {
		amount := domain.WalletAmount{Coin: "USDT", Total: dec(total)}
		if free != "" {
			amount.Free = decimal.NewNullDecimal(dec(free))
		}
		return domain.Wallet{Name: name, ReadAt: &at, Amounts: []domain.WalletAmount{amount}}
	}
	need := Need{Amount: dec("30")}
	for name, c := range map[string]struct {
		wallet domain.Wallet
		amount string
		need   Need
		refuse string
	}{
		"free":                           {wallet(domain.WalletFunding, "100", "100"), "100", Need{Unknown: []string{"x"}}, ""},
		"more than free":                 {wallet(domain.WalletFunding, "100", "10"), "11", need, "only 10 USDT is free"},
		"free not stated":                {wallet(domain.WalletFunding, "100", ""), "1", need, "does not say how much"},
		"leaves what is needed":          {wallet(domain.WalletTrading, "100", "100"), "70", need, ""},
		"would leave less than needed":   {wallet(domain.WalletTrading, "100", "100"), "71", need, "needs 30"},
		"a need that cannot be told":     {wallet(domain.WalletTrading, "100", "100"), "1", Need{Unknown: []string{"no price"}}, "no price"},
		"a wallet that was not read":     {domain.Wallet{Name: domain.WalletFunding, Problem: "timeout"}, "1", need, "not read"},
		"a wallet with none of the coin": {domain.Wallet{Name: domain.WalletFunding, ReadAt: &at}, "1", need, "only 0"},
	} {
		err := Cover(a, c.wallet, "USDT", dec(c.amount), c.need)
		if (err == nil) != (c.refuse == "") || err != nil && !strings.Contains(err.Error(), c.refuse) {
			t.Errorf("%s: %v, want %q", name, err, c.refuse)
		}
	}
}

func TestADigestIsOfWhatIsStillToBeMade(t *testing.T) {
	m := move()
	all := Digest("USDT", m.Send.Steps)
	if all != Digest("USDT", m.Send.Steps) || all == Digest("USDC", m.Send.Steps) {
		t.Error("a digest names the coin and nothing else changes it")
	}
	changed := move()
	changed.Send.Steps[1].KeyAccountID = "another"
	if all == Digest("USDT", changed.Send.Steps) {
		t.Error("another key is not another plan")
	}
	claim(&m, 1)
	Apply(&m, 1, Outcome{State: domain.SendCredited}, start)
	if all == Digest("USDT", m.Send.Steps) {
		t.Error("what arrived is still in the digest")
	}
}
