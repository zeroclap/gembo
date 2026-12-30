package reconcile

import (
	"slices"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// movedWithin is how far apart a venue may stamp a transfer in its ledger and in
// its list of transfers.
const movedWithin = 2 * time.Minute

// transferTypes are the ledger types of a transfer, by venue. Only such a row is
// matched to a movement by its amount and time.
var transferTypes = map[string][]string{
	"aster":   {"TRANSFER"},
	"binance": {"TRANSFER"},
	"bybit":   {"TRANSFER_IN", "TRANSFER_OUT"},
	"okx":     {"1"},
}

// splitMoved takes out of an account's unowned rows those that are a movement the
// venue lists: money moved in or out of the wallet the perpetuals are margined
// from (issue #374). A movement explains one row at most.
//
// A row is matched by the venue's id of the movement where the ledger has it, and
// else by coin, signed amount and time, to the nearest in time. A row that two
// movements fit equally well still takes one: they are the same amount of the
// same coin, so the sum is right whichever it is.
func splitMoved(rows []domain.LedgerEntry, movements []domain.Movement) (moved []domain.MovedEntry, unowned []domain.LedgerEntry) {
	used := make([]bool, len(movements))
	match := make([]int, len(rows))
	fits := func(e domain.LedgerEntry, i int) bool {
		m := movements[i]
		change, ok := m.TradingChange()
		return !used[i] && ok && m.Status != domain.MovementFailed && m.Coin == e.Currency && change.Equal(e.Change)
	}
	for r, e := range rows {
		match[r] = -1
		if e.Symbol != "" {
			continue
		}
		for i, m := range movements {
			if m.VenueID != "" && (e.Key == m.VenueID || strings.HasPrefix(e.Key, m.VenueID+":")) && fits(e, i) {
				match[r], used[i] = i, true
				break
			}
		}
	}
	for r, e := range rows {
		if match[r] >= 0 || e.Symbol != "" || !slices.Contains(transferTypes[e.ExchangeID], e.Type) {
			continue
		}
		best, nearest := -1, movedWithin+1
		for i, m := range movements {
			if d := e.At.Sub(m.At).Abs(); d < nearest && fits(e, i) {
				best, nearest = i, d
			}
		}
		if best >= 0 {
			match[r], used[best] = best, true
		}
	}
	for r, e := range rows {
		if match[r] < 0 {
			unowned = append(unowned, e)
			continue
		}
		m := movements[match[r]]
		moved = append(moved, domain.MovedEntry{LedgerEntry: e, MovementID: m.ID, Kind: m.Kind})
	}
	return moved, unowned
}
