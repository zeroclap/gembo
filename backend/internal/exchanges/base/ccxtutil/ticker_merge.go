package ccxtutil

import (
	"github.com/zeroclap/gembo/internal/domain"
)

// ApplyTickerUpdate merges a full ticker update (from WatchTickers) into the
// in-memory state and returns the merged result. Fields from WatchTickers
// (Price, High24h, Low24h, Volume24h, Change24h) always overwrite state.
// Bid/Ask are only overwritten if the update carries non-zero values, preserving
// values previously received from WatchBidsAsks. BidQty, AskQty, SourceTime and
// QuoteReceivedAt always describe the bid/ask currently held, so they only
// change together with Bid/Ask; ReceivedAt and UpdatedAt advance on every
// update.
func ApplyTickerUpdate(state map[string]*domain.Ticker, t domain.Ticker) *domain.Ticker {
	existing, ok := state[t.Symbol]
	if !ok {
		cp := t
		state[t.Symbol] = &cp
		return &cp
	}

	existing.Price = t.Price
	existing.High24h = t.High24h
	existing.Low24h = t.Low24h
	existing.Volume24h = t.Volume24h
	existing.Change24h = t.Change24h
	existing.UpdatedAt = t.UpdatedAt
	existing.ReceivedAt = t.ReceivedAt

	// Only overwrite bid/ask if WatchTickers actually provided them (non-zero).
	if !t.Bid.IsZero() {
		existing.Bid = t.Bid
		existing.BidQty = t.BidQty
		existing.SourceTime = t.SourceTime
		existing.QuoteReceivedAt = t.QuoteReceivedAt
	}
	if !t.Ask.IsZero() {
		existing.Ask = t.Ask
		existing.AskQty = t.AskQty
		existing.SourceTime = t.SourceTime
		existing.QuoteReceivedAt = t.QuoteReceivedAt
	}

	return existing
}

// ApplyBidAskUpdate merges a bid/ask update (from WatchBidsAsks) into the
// in-memory state and returns the merged result. Only Bid, Ask, BidQty, AskQty,
// SourceTime, QuoteReceivedAt, ReceivedAt, and UpdatedAt are overwritten; all
// other fields are preserved from previous WatchTickers data.
func ApplyBidAskUpdate(state map[string]*domain.Ticker, t domain.Ticker) *domain.Ticker {
	existing, ok := state[t.Symbol]
	if !ok {
		cp := t
		state[t.Symbol] = &cp
		return &cp
	}

	existing.Bid = t.Bid
	existing.Ask = t.Ask
	existing.BidQty = t.BidQty
	existing.AskQty = t.AskQty
	existing.UpdatedAt = t.UpdatedAt
	existing.ReceivedAt = t.ReceivedAt
	existing.SourceTime = t.SourceTime
	existing.QuoteReceivedAt = t.QuoteReceivedAt

	return existing
}

// HasBook reports whether a merged ticker holds a top of book. A venue with
// separate price and book streams (Binance, Gate) can deliver the price first;
// that state would be served as bid = ask = 0, so the adapters do not publish
// it (issue #31). A book with one empty side is the venue's own and counts.
func HasBook(t domain.Ticker) bool {
	return !t.Bid.IsZero() || !t.Ask.IsZero()
}
