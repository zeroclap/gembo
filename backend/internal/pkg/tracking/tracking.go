// Package tracking follows the transfers a user declared through what the venues
// list of their accounts (issue #382). It asks no venue and sends nothing:
// Advance takes the transfers and the movements and returns what the transfers
// are now, and Follow does that over what is stored.
//
// A match is never a guess. A movement is taken for a step when it is the only
// one that fits it and it fits no other transfer. Where more fit, none is taken:
// the transfer names them and the operator says which (Pin). Two transfers of
// the very same terms are the one exception: which of them a movement is put on
// makes no difference, so the older one takes it.
//
// What fits a step is a movement of the coin, on the step's account and of the
// right kind, of an amount the step could have moved, from shortly before the
// transfer was declared until it expires:
//
//   - a withdrawal of the sending account, to the step's address where both are
//     known, and a deposit of the receiving one, to the same address and with the
//     same transaction where both state them;
//   - the sending and the receiving record of a transfer between accounts, or the
//     record of a move between wallets, of exactly the amount;
//   - a wallet venue's own deposit or withdrawal.
//
// Sent is not arrived: a transfer is credited by a finished record where the
// money arrived, or by the operator's word (Confirm) for a venue that lists
// none.
package tracking

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// Lookback is how long before a transfer was declared its movements are
	// looked for: an operator often makes the move first. An older one is pinned.
	Lookback = 30 * time.Minute
	// Expiry is how long a transfer of which nothing was seen is followed.
	Expiry = 7 * 24 * time.Hour
	// clockSkew is how far before the sending the receiving may be stamped.
	clockSkew = 5 * time.Minute
)

// ErrNotAStep says that a movement is not a record of any step of a transfer.
var ErrNotAStep = errors.New("not a record of any step of this transfer")

// side is what a record shows of a step.
type side int

const (
	sending side = iota
	receiving
)

// recordOf says which side of a step a movement is a record of, false for
// neither. It says nothing of the amount or the time.
func recordOf(t domain.Transfer, s domain.TransferStep, m domain.Movement) (side, bool) {
	if m.Coin != t.Coin {
		return 0, false
	}
	switch s.Kind {
	case domain.TransferStepWallet:
		return receiving, m.Kind == domain.MovementWallet && m.AccountID == s.From.AccountID &&
			(s.From.Wallet == "" || m.FromWallet == s.From.Wallet) && m.ToWallet == s.To.Wallet
	case domain.TransferStepAccount:
		switch {
		case m.Kind != domain.MovementAccount:
		case m.AccountID == s.From.AccountID && m.FromWallet != "" && m.ToWallet == "":
			return sending, true
		case m.AccountID == s.To.AccountID && m.ToWallet != "" && m.FromWallet == "":
			return receiving, true
		}
	case domain.TransferStepChain:
		switch {
		case m.Kind == domain.MovementWithdrawal && m.AccountID == s.From.AccountID && !walletVenue(s.From.ExchangeID):
			return sending, true
		// A withdrawal to a main wallet arrives there, which no venue lists.
		case m.Kind == domain.MovementDeposit && m.AccountID == s.To.AccountID && !walletVenue(s.To.ExchangeID):
			return receiving, true
		}
	case domain.TransferStepBridge:
		// The venue's own record of money coming in from the main wallet, or
		// leaving for it.
		if m.AccountID != s.From.AccountID {
			return 0, false
		}
		if s.From.AccountID == t.To.AccountID {
			return receiving, m.Kind == domain.MovementDeposit
		}
		return receiving, m.Kind == domain.MovementWithdrawal
	}
	return 0, false
}

func walletVenue(exchangeID string) bool { return exchangeID == "aster" || exchangeID == "hyperliquid" }

func addressKey(address string) string {
	if strings.HasPrefix(address, "0x") {
		return strings.ToLower(address)
	}
	return address
}

func txKey(id string) string { return strings.TrimPrefix(strings.ToLower(id), "0x") }

func differ(a, b string) bool { return a != "" && b != "" && a != b }

// fits says whether the amount of a movement is one the step could have moved.
// fee is the sending record's, when there is one.
func fits(t domain.Transfer, s domain.TransferStep, m domain.Movement, fee decimal.NullDecimal) bool {
	a := t.Amount
	switch s.Kind {
	case domain.TransferStepWallet:
		return m.Amount.IsPositive() && m.Amount.LessThanOrEqual(a)
	case domain.TransferStepAccount:
		return m.Amount.Equal(a)
	}
	if m.Amount.GreaterThan(a) {
		return false
	}
	// What a venue takes may be in the amount or beside it, and may have changed
	// since it was planned: twice the greatest fee stated is allowed for.
	most := decimal.Zero
	stated := false
	for _, f := range []decimal.NullDecimal{t.PlannedFee, fee, m.Fee} {
		if f.Valid {
			most, stated = decimal.Max(most, f.Decimal), true
		}
	}
	slack := decimal.Max(most.Mul(decimal.NewFromInt(2)), a.Mul(decimal.New(1, -3)))
	if !stated || s.Kind == domain.TransferStepBridge || walletVenue(s.From.ExchangeID) {
		slack = decimal.Max(slack, a.Mul(decimal.New(2, -2)))
	}
	return m.Amount.GreaterThanOrEqual(a.Sub(slack))
}

// inTime says whether a movement happened while the transfer was followed.
func inTime(t domain.Transfer, m domain.Movement) bool {
	return !m.At.Before(t.CreatedAt.Add(-Lookback)) && !m.At.After(t.ExpiresAt)
}

// found is a step's records.
type found struct {
	send, receive *domain.Movement
}

// records reads the step's own movements back.
func records(t domain.Transfer, s domain.TransferStep, byID map[string]domain.Movement) found {
	var f found
	for _, id := range s.MovementIDs {
		m, ok := byID[id]
		if !ok {
			continue
		}
		if at, ok := recordOf(t, s, m); ok && at == sending {
			f.send = &m
		} else if ok {
			f.receive = &m
		}
	}
	return f
}

// candidates are the movements that fit one side of a step, among those no
// transfer holds.
func candidates(t domain.Transfer, s domain.TransferStep, want side, have found, movements []domain.Movement, claimed map[string]bool) []domain.Movement {
	var fee decimal.NullDecimal
	if have.send != nil {
		fee = have.send.Fee
	}
	var out []domain.Movement
	for _, m := range movements {
		at, ok := recordOf(t, s, m)
		if !ok || at != want || claimed[m.ID] || m.Status == domain.MovementFailed || !inTime(t, m) || !fits(t, s, m, fee) {
			continue
		}
		if s.Kind == domain.TransferStepChain {
			if differ(addressKey(s.Address), addressKey(m.Address)) || differ(s.Tag, m.Tag) {
				continue
			}
			if have.send != nil && want == receiving && (differ(txKey(have.send.TxID), txKey(m.TxID)) ||
				differ(addressKey(have.send.Address), addressKey(m.Address)) || m.At.Before(have.send.At.Add(-clockSkew))) {
				continue
			}
			if have.receive != nil && want == sending && (differ(txKey(have.receive.TxID), txKey(m.TxID)) ||
				differ(addressKey(have.receive.Address), addressKey(m.Address)) || have.receive.At.Before(m.At.Add(-clockSkew))) {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// terms is what makes two transfers the same to a match.
func terms(t domain.Transfer) string {
	return strings.Join([]string{t.From.AccountID, t.From.Wallet, t.To.AccountID, t.To.Wallet, t.Coin, t.Amount.String(),
		t.Network, string(t.Origin), t.Purpose}, "\x00")
}

// read says whether every movement the transfer's steps name is in byID.
func read(t domain.Transfer, byID map[string]domain.Movement) bool {
	for _, s := range t.Steps {
		for _, id := range s.MovementIDs {
			if _, ok := byID[id]; !ok {
				return false
			}
		}
	}
	return true
}

// Advance takes a user's transfers and the movements of their accounts and
// returns the transfers that changed. A transfer is left as it is when a
// movement its steps name is not among them; transfers that are no longer open
// only keep theirs from being taken.
func Advance(transfers []domain.Transfer, movements []domain.Movement, now time.Time) []domain.Transfer {
	byID := map[string]domain.Movement{}
	for _, m := range movements {
		byID[m.ID] = m
	}
	movements = slices.Clone(movements)
	slices.SortFunc(movements, func(a, b domain.Movement) int {
		return cmp.Or(a.At.Compare(b.At), strings.Compare(a.ID, b.ID))
	})

	all := slices.Clone(transfers)
	slices.SortStableFunc(all, func(a, b domain.Transfer) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	claimed := map[string]bool{}
	before := map[string]string{}
	for i := range all {
		all[i] = clone(all[i])
		before[all[i].ID] = fingerprint(all[i])
		if all[i].Status == domain.TransferCancelled {
			continue
		}
		for _, s := range all[i].Steps {
			for _, id := range s.MovementIDs {
				claimed[id] = true
			}
		}
	}

	// A record that fails after it was taken is let go of, so that a move made
	// again is followed.
	for i := range all {
		if all[i].Status.Open() && all[i].Send == nil {
			release(&all[i], byID, claimed)
		}
	}

	// The records of the moves Gembo sends are found first: it knows what it
	// sent, so none of them is left for a move made by hand to take.
	for i := range all {
		if all[i].Send != nil {
			link(&all[i], movements, claimed)
		}
	}

	// Each pass takes what fits one transfer alone; what was taken can make the
	// rest of another unambiguous.
	for {
		wanting := map[string][]int{} // the transfers each movement fits
		type claim struct {
			transfer, step int
			movement       string
		}
		var claims []claim
		for i := range all {
			t := &all[i]
			if t.Send != nil || !t.Status.Open() || !read(*t, byID) {
				continue
			}
			t.Candidates = []string{}
			// offer records what fits one side of a step, and says how many did.
			offer := func(j int, want side, have found) int {
				fit := candidates(*t, t.Steps[j], want, have, movements, claimed)
				for _, m := range fit {
					wanting[m.ID] = append(wanting[m.ID], i)
					if len(fit) > 1 {
						note(t, m.ID)
					}
				}
				if len(fit) == 1 {
					claims = append(claims, claim{i, j, fit[0].ID})
				}
				return len(fit)
			}
			for j, s := range t.Steps {
				if !s.Followed {
					continue
				}
				have := records(*t, s, byID)
				// The sending record is taken first, so that the receiving one is
				// judged against it. Where several sendings fit, the arrival may still
				// be clear, and then says which it was.
				if have.send == nil && offer(j, sending, have) == 1 {
					continue
				}
				if have.receive == nil {
					offer(j, receiving, have)
				}
			}
		}
		taken := false
		for _, c := range claims {
			if claimed[c.movement] {
				continue
			}
			// Another transfer that the movement fits too makes it nobody's, unless
			// the two are the same, when the older takes it.
			shared := false
			for _, other := range wanting[c.movement] {
				if other != c.transfer && (terms(all[other]) != terms(all[c.transfer]) || other < c.transfer) {
					shared = true
				}
			}
			if shared {
				note(&all[c.transfer], c.movement)
				continue
			}
			claimed[c.movement] = true
			s := &all[c.transfer].Steps[c.step]
			s.MovementIDs = append(s.MovementIDs, c.movement)
			taken = true
		}
		if !taken {
			break
		}
	}

	var changed []domain.Transfer
	for i := range all {
		t := &all[i]
		// What a move Gembo sends is at is said by its send, not by the records.
		if t.Send == nil && t.Status.Open() && read(*t, byID) {
			settle(t, byID, now)
		}
		if fingerprint(*t) != before[t.ID] {
			t.UpdatedAt = now
			changed = append(changed, *t)
		}
	}
	return changed
}

func clone(t domain.Transfer) domain.Transfer {
	t.Steps = slices.Clone(t.Steps)
	for i := range t.Steps {
		t.Steps[i].MovementIDs = append([]string{}, t.Steps[i].MovementIDs...)
	}
	t.Candidates = append([]string{}, t.Candidates...)
	return t
}

func note(t *domain.Transfer, id string) {
	if !slices.Contains(t.Candidates, id) {
		t.Candidates = append(t.Candidates, id)
		slices.Sort(t.Candidates)
	}
}

func release(t *domain.Transfer, byID map[string]domain.Movement, claimed map[string]bool) {
	for j := range t.Steps {
		s := &t.Steps[j]
		s.MovementIDs = slices.DeleteFunc(s.MovementIDs, func(id string) bool {
			m, ok := byID[id]
			if ok && m.Status == domain.MovementFailed {
				delete(claimed, id)
				return true
			}
			return false
		})
	}
}

// linkSlack is how long after a step arrived its record may be stamped.
const linkSlack = 10 * time.Minute

// link puts on the steps of a move Gembo sent the records the venue lists of its
// calls: the one with the venue's id of the call where the venue lists it under
// that, else the only one that fits. A record is never taken for a call that was
// not sent.
func link(t *domain.Transfer, movements []domain.Movement, claimed map[string]bool) {
	for j := range t.Steps {
		s := &t.Steps[j]
		var call *domain.SendStep
		for k := range t.Send.Steps {
			if t.Send.Steps[k].N == s.N {
				call = &t.Send.Steps[k]
			}
		}
		if call == nil || call.State != domain.SendCredited && !call.State.InFlight() {
			continue
		}
		have := map[side]bool{}
		for _, m := range movements {
			if !slices.Contains(s.MovementIDs, m.ID) {
				continue
			}
			if at, ok := recordOf(*t, *s, m); ok {
				have[at] = true
			}
		}
		wants := []side{receiving}
		if s.Kind == domain.TransferStepAccount {
			wants = []side{sending, receiving}
		}
		for _, want := range wants {
			if have[want] {
				continue
			}
			var byID, fitting []domain.Movement
			for _, m := range movements {
				at, ok := recordOf(*t, *s, m)
				if !ok || at != want || claimed[m.ID] || m.Status == domain.MovementFailed {
					continue
				}
				if call.VenueID != "" && m.VenueID == call.VenueID {
					byID = append(byID, m)
				} else if sentWithin(*call, m) && m.Amount.Equal(call.Amount) && !listsByCallID(call.ExchangeID) {
					fitting = append(fitting, m)
				}
			}
			if len(byID) == 0 {
				byID = fitting
			}
			if len(byID) != 1 {
				continue
			}
			claimed[byID[0].ID] = true
			s.MovementIDs = append(s.MovementIDs, byID[0].ID)
		}
	}
}

// listsByCallID says whether the venue lists a transfer under the id it answered
// the call with. OKX lists the entry of its ledger, which has an id of its own.
func listsByCallID(exchangeID string) bool { return exchangeID == "bybit" || exchangeID == "binance" }

func sentWithin(call domain.SendStep, m domain.Movement) bool {
	from := call.ClaimedAt
	if from == nil {
		from = call.SentAt
	}
	if from == nil || m.At.Before(from.Add(-clockSkew)) {
		return false
	}
	return call.CreditedAt == nil || !m.At.After(call.CreditedAt.Add(linkSlack))
}

// settle says what a transfer's records make of it.
func settle(t *domain.Transfer, byID map[string]domain.Movement, now time.Time) {
	last := -1
	for j, s := range t.Steps {
		if s.Followed {
			last = j
		}
	}
	var fee decimal.NullDecimal
	feeKnown, chains := true, 0
	seen := false
	t.SentAt = nil
	for j := range t.Steps {
		s := &t.Steps[j]
		if !s.Followed {
			continue
		}
		have := records(*t, *s, byID)
		s.Status, s.SentAt, s.CreditedAt = domain.StepPlanned, nil, nil
		if have.send != nil {
			at := have.send.At
			s.Status, s.SentAt = domain.StepSent, &at
			seen = true
			if t.SentAt == nil || at.Before(*t.SentAt) {
				t.SentAt = &at
			}
		}
		if have.receive != nil {
			seen = true
			if s.Status == domain.StepPlanned {
				s.Status = domain.StepSent
			}
			if have.receive.Status == domain.MovementDone {
				at := have.receive.At
				s.Status, s.CreditedAt = domain.StepCredited, &at
			}
		}
		switch s.Kind {
		case domain.TransferStepChain:
			chains++
			if have.send == nil || !have.send.Fee.Valid || have.send.FeeCoin != "" && have.send.FeeCoin != t.Coin {
				feeKnown = false
				break
			}
			sum := have.send.Fee.Decimal
			if have.receive != nil && have.receive.Fee.Valid {
				sum = sum.Add(have.receive.Fee.Decimal)
			}
			fee = decimal.NewNullDecimal(fee.Decimal.Add(sum))
		case domain.TransferStepBridge:
			// A venue's bridge states no fee.
			feeKnown = false
		}
		if j == last && s.Status == domain.StepCredited {
			t.Status, t.Proof, t.CreditedAt = domain.TransferCredited, domain.ProofVenue, s.CreditedAt
			t.Arrived = decimal.NewNullDecimal(have.receive.Amount)
		}
	}
	switch {
	case !feeKnown:
		t.ActualFee = decimal.NullDecimal{}
	case chains > 0:
		t.ActualFee = fee
	default:
		t.ActualFee = decimal.NewNullDecimal(decimal.Zero)
	}
	if !seen {
		t.ActualFee = decimal.NullDecimal{}
	}
	switch {
	case t.Status == domain.TransferCredited:
		// What arrived at the end went through every step before it.
		for j := range t.Steps {
			if s := &t.Steps[j]; s.Followed && s.Status != domain.StepCredited {
				s.Status = domain.StepCredited
			}
		}
		t.Candidates = []string{}
	case seen:
		t.Status = domain.TransferSent
	case now.After(t.ExpiresAt):
		t.Status = domain.TransferExpired
	default:
		t.Status = domain.TransferWaiting
	}
}

// fingerprint is what of a transfer a match can change.
func fingerprint(t domain.Transfer) string {
	var b strings.Builder
	stamp := func(at *time.Time) string {
		if at == nil {
			return ""
		}
		return at.UTC().Format(time.RFC3339Nano)
	}
	figure := func(d decimal.NullDecimal) string {
		if !d.Valid {
			return "?"
		}
		return d.Decimal.String()
	}
	fmt.Fprint(&b, t.Status, t.Proof, figure(t.ActualFee), figure(t.Arrived), stamp(t.SentAt), stamp(t.CreditedAt), t.Candidates)
	for _, s := range t.Steps {
		fmt.Fprint(&b, s.Status, s.MovementIDs, stamp(s.SentAt), stamp(s.CreditedAt))
	}
	return b.String()
}

// Pin puts movements on a transfer's steps because the operator says they are
// its records. A side that already had another record takes the new one. The
// amount and the time are the operator's to judge; the account, kind and coin
// must be the step's.
func Pin(t domain.Transfer, movements []domain.Movement, byID map[string]domain.Movement) (domain.Transfer, error) {
	t = clone(t)
	for _, m := range movements {
		placed := false
		for j := range t.Steps {
			s := &t.Steps[j]
			at, ok := recordOf(t, *s, m)
			if !s.Followed || !ok {
				continue
			}
			s.MovementIDs = slices.DeleteFunc(s.MovementIDs, func(id string) bool {
				old, known := byID[id]
				other, fits := recordOf(t, *s, old)
				return id == m.ID || known && fits && other == at
			})
			s.MovementIDs = append(s.MovementIDs, m.ID)
			placed = true
			break
		}
		if !placed {
			return t, fmt.Errorf("movement %s is %w", m.ID, ErrNotAStep)
		}
	}
	return t, nil
}

// Confirm takes the operator's word that the money arrived.
func Confirm(t domain.Transfer, now time.Time) domain.Transfer {
	t = clone(t)
	t.Status, t.Proof, t.CreditedAt, t.UpdatedAt = domain.TransferCredited, domain.ProofOperator, &now, now
	t.Candidates = []string{}
	for j := range t.Steps {
		if t.Steps[j].Followed {
			t.Steps[j].Status = domain.StepCredited
		}
	}
	return t
}
