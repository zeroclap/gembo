package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// Ticker is a real-time price snapshot for a market.
type Ticker struct {
	ExchangeID string          `json:"exchange_id"`
	Symbol     string          `json:"symbol"`
	Price      decimal.Decimal `json:"price"` // last traded price
	Bid        decimal.Decimal `json:"bid"`
	Ask        decimal.Decimal `json:"ask"`
	// BidQty and AskQty are the sizes at Bid and Ask, in base units (a venue
	// that states contracts has them converted). Null where the venue did not
	// send one, the market's contract size is not known, or the venue's unit is
	// not verified (ccxtutil.SetTopOfBook). They belong to the quote: they
	// change with Bid and Ask and are as old.
	BidQty    decimal.NullDecimal `json:"bid_qty"`
	AskQty    decimal.NullDecimal `json:"ask_qty"`
	High24h   decimal.Decimal     `json:"high_24h"`
	Low24h    decimal.Decimal     `json:"low_24h"`
	Volume24h decimal.Decimal     `json:"volume_24h"`
	// Change24h is the change in percent over a rolling 24 h window. It is null
	// for a venue where that is not verified (ccxtutil.MapTicker) and until the
	// venue has reported it.
	Change24h decimal.NullDecimal `json:"change_24h"`
	UpdatedAt time.Time           `json:"updated_at"` // duplicate of ReceivedAt, kept for API compatibility; remove once API consumers read received_at

	SourceTime time.Time `json:"source_time"` // exchange-reported timestamp of the bid/ask; zero if absent
	ReceivedAt time.Time `json:"received_at"` // local time the update was received
	// QuoteReceivedAt is the local time the bid/ask currently held was received.
	// It differs from ReceivedAt on a venue with separate price and book streams
	// (Binance, Gate), where a price update advances ReceivedAt and leaves the
	// quote as it was.
	QuoteReceivedAt time.Time `json:"quote_received_at"`
}
