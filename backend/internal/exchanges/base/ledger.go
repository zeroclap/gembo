package base

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// LedgerEntry is one row of the venue's own account ledger (issue #70): Bybit's
// transaction log, Binance's income history, OKX's bills. The venue reports what
// it charged and paid, so a row is the venue's word on a position's P&L and not
// Gembo's.
//
// Every amount is signed as it moves the balance: a fee paid is negative, funding
// received is positive. Change is what the row did to the balance; the parts the
// adapter could name are PricePnL, Funding and Fee. What is left of Change after
// them, such as a transfer, belongs to no position (Other).
type LedgerEntry struct {
	// Key identifies the row on its account: the venue's own ID, or a digest of
	// the row when it gives none (Bybit's transaction log has no ID).
	Key      string `json:"key"`
	Type     string `json:"type"`   // the venue's own type of the row, like "REALIZED_PNL"
	Symbol   string `json:"symbol"` // unified; empty for a row that belongs to no market
	Currency string `json:"currency"`

	Change   decimal.Decimal `json:"change"`
	PricePnL decimal.Decimal `json:"price_pnl"`
	Funding  decimal.Decimal `json:"funding"`
	Fee      decimal.Decimal `json:"fee"`

	// OrderID and TradeID are the venue's, and match a fill of Gembo's. A venue
	// states one, both or neither: Binance's income history has no order ID, and
	// a funding row has neither.
	OrderID string `json:"order_id,omitempty"`
	TradeID string `json:"trade_id,omitempty"`
	// ClientOrderID is the ID Gembo gave the order, where the venue shows it
	// (issue #67); empty for orders sent before client IDs.
	ClientOrderID string `json:"client_order_id,omitempty"`

	Timestamp time.Time       `json:"timestamp"`
	Raw       json.RawMessage `json:"raw,omitempty"`
}

// Other is what the row moved that is neither price P&L, funding nor a fee.
func (e LedgerEntry) Other() decimal.Decimal {
	return e.Change.Sub(e.PricePnL).Sub(e.Funding).Sub(e.Fee)
}

// LedgerQuery says which rows of the ledger are wanted.
type LedgerQuery struct {
	// Since is the earliest row wanted. Venues answer for a limited span from it
	// (seven days for Binance's income history and OKX's bills).
	Since time.Time
	// Until, when set, is the latest row wanted.
	Until time.Time
}

// LedgerPage is what one request for the ledger returned.
type LedgerPage struct {
	Entries []LedgerEntry
	// Full says the venue gave as many rows as one request may hold, so that the
	// ledger may hold more in the span asked for. A caller that needs every row
	// must not treat a full page as the whole span.
	Full bool
}

// LedgerKey is the Key of a row that has no ID of its own: a digest of the row as
// the venue sent it. The same row always gives the same key.
func LedgerKey(info map[string]any) string {
	raw, err := json.Marshal(info) // encoding/json sorts map keys
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// InfoString reads a field of a venue's raw row as text. Venues send an ID or an
// amount as a string or as a number, so both are accepted; a missing field is "".
func InfoString(info map[string]any, key string) string {
	switch v := info[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		return v.String()
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	}
	return ""
}

// InfoDecimal reads a field of a venue's raw row as a number. A venue leaves a
// field it has no value for empty, which reads as zero; ok is false for a field
// that is there but is not a number, so that a row is not read as zero by mistake.
func InfoDecimal(info map[string]any, key string) (d decimal.Decimal, ok bool) {
	s := InfoString(info, key)
	if s == "" {
		return decimal.Zero, true
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, false
	}
	return d, true
}

// RawInfo is a venue's raw row as JSON, to be stored beside what was read of it.
func RawInfo(info map[string]any) json.RawMessage {
	if info == nil {
		return nil
	}
	b, err := json.Marshal(info)
	if err != nil {
		return nil
	}
	return b
}

// FirstNonEmpty is the first of values that is not empty, or "".
func FirstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// Domain is the row as it is stored for an account.
func (e LedgerEntry) Domain(a domain.LedgerAccount) domain.LedgerEntry {
	return domain.LedgerEntry{
		UserID: a.UserID, CredentialID: a.CredentialID, ExchangeID: a.ExchangeID,
		Key: e.Key, Type: e.Type, Symbol: e.Symbol, Currency: e.Currency,
		Change: e.Change, PricePnL: e.PricePnL, Funding: e.Funding, Fee: e.Fee,
		OrderID: e.OrderID, TradeID: e.TradeID, ClientOrderID: e.ClientOrderID,
		At: e.Timestamp, Raw: e.Raw,
	}
}
