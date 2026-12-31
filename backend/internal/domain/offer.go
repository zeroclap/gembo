package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
)

// The offer a position is opened on (issues #207 and #209, from the design in
// #205). An opportunity has a key, the same for as long as it is listed, and a
// version, a hash of its terms at one recompute: the key says which opportunity,
// the version what was shown of it. The position's deal keeps the offer as the
// API read it at create, or why there is none, and what the client says it showed
// when that is another version (deals.offer_at_create, offer_shown and
// offer_drift). The offer is never empty: it has to say whether there was no
// opportunity or whether none could be read.

// The codes an open is refused with for its offer. Only a bound that the request
// names refuses, and a refused open makes no position; POST /v1/deals keeps it
// as a refused deal (issue #215).
const (
	CodeOfferGone        = "offer_gone"         // no opportunity for the pair, in this direction
	CodeOfferUnavailable = "offer_unavailable"  // it could not be read
	CodeOfferStale       = "offer_stale"        // its quotes are older than max_offer_age_ms
	CodeEdgeBelowMinimum = "edge_below_minimum" // its net APR or net spread is under the minimum
)

// CodeTopBelowMinimum is that less can be traded at the quoted prices than an
// armed deal requires, or how much is not known (issue #216). No request is
// refused with it: an armed deal waits.
const CodeTopBelowMinimum = "top_below_minimum"

// OfferSchema says how a stored offer is to be read.
type OfferSchema int

const (
	// OfferSchemaLegacy is an offer from before offers were typed: the
	// opportunity as the API served it, held in Legacy.
	OfferSchemaLegacy OfferSchema = 0
	// OfferSchemaV1 is an Offer whose Arbitrage is the domain type of this name.
	OfferSchemaV1 OfferSchema = 1
)

// OfferAbsence says why there is no opportunity in an offer.
type OfferAbsence string

const (
	// OfferGone is stored when the store held no opportunity for the pair, in the
	// position's direction and of its strategy, at create.
	OfferGone OfferAbsence = "gone"
	// OfferLookupFailed is stored when the opportunity could not be read at create:
	// the store failed, or what it held could not be used.
	OfferLookupFailed OfferAbsence = "lookup_failed"
	// OfferLegacyEmpty is the backfill of a position that stored `{}`.
	OfferLegacyEmpty OfferAbsence = "legacy_empty"
)

// Offer is one opportunity as somebody read it, or why there is none.
type Offer struct {
	Schema  OfferSchema `json:"schema"`
	Key     string      `json:"key"`
	Version string      `json:"version,omitempty"`
	// Absent is set when there is no Arbitrage.
	Absent    OfferAbsence    `json:"absent,omitempty"`
	Arbitrage *Arbitrage      `json:"arbitrage,omitempty"` // OfferSchemaV1
	Legacy    json.RawMessage `json:"legacy,omitempty"`    // OfferSchemaLegacy
	ReadAt    time.Time       `json:"read_at,omitzero"`    // when the API read it
}

// OfferRecord is what the API keeps of a new position's offer, to make its deal
// with. The Offer is the API's own read, which is what any bound was held
// against. Shown is what the client says it showed, supplied by the client and
// trusted for nothing; it is kept only when its version is not the one read, and
// Drift says how far apart they are.
type OfferRecord struct {
	Offer
	Shown *Offer
	Drift *OfferDrift
}

// OfferDrift is how far what the client showed is from what the API read. The
// deltas are what was read less what was shown, in percentage points, and the one
// of the strategy is set when both sides have an opportunity. The ages are of the
// older quote of each at create, null when not known.
type OfferDrift struct {
	NetAPRDelta    decimal.NullDecimal `json:"net_apr_delta"`
	NetSpreadDelta decimal.NullDecimal `json:"net_spread_delta"`
	ShownAgeMs     *int64              `json:"shown_age_ms"`
	ReadAgeMs      *int64              `json:"read_age_ms"`
}

// OpportunityKey is the identity of an opportunity that stays the same across
// recomputes: its strategy, symbol and direction. long and short are the
// exchanges to go long and short on (for a spread, to buy and sell on).
func OpportunityKey(kind ArbitrageType, symbol, long, short string) string {
	return string(kind) + "|" + symbol + "|" + long + "|" + short
}

// Key is the OpportunityKey of a, or "" when a lacks the body of its type.
func (a Arbitrage) Key() string {
	long, short := a.Direction()
	if long == "" || short == "" {
		return ""
	}
	return OpportunityKey(a.Type, a.Symbol, long, short)
}

// offerVersionScheme starts every version. Changing which fields are hashed
// changes what a version means, and bumps it.
const offerVersionScheme = "v2:"

// ContentVersion is a hash of the terms of the opportunity: its rates, quotes and
// their source times, fees and what it paid. What changes on a recompute without
// the terms changing, or is added when it is served, is left out: updated_at, the
// seconds until the next payment, recommended and the timing, and the key and version
// themselves. Versions are compared, never parsed. TestContentVersionIsPinned
// pins the hash of one opportunity, so that a change to a field that alters
// versions is seen.
func (a Arbitrage) ContentVersion() (string, error) {
	a.OfferKey, a.Version, a.UpdatedAt = "", "", time.Time{}
	if a.Funding != nil {
		funding := *a.Funding // the caller's is not changed
		funding.NextPayment.TimeUntilSecs = 0
		funding.Recommended = false
		funding.Timing = nil
		a.Funding = &funding
	}
	b, err := json.Marshal(a)
	if err != nil {
		return "", fmt.Errorf("hash the terms of an opportunity: %w", err)
	}
	sum := sha256.Sum256(b)
	return offerVersionScheme + hex.EncodeToString(sum[:])[:16], nil
}

// Identify sets the key and version of a from what it holds. Whoever writes an
// opportunity calls it last, so that both are of what is written.
func (a *Arbitrage) Identify() error {
	version, err := a.ContentVersion()
	if err != nil {
		return err
	}
	a.OfferKey, a.Version = a.Key(), version
	return nil
}

// OldestQuoteAge is how old the older of the two quotes behind the opportunity is
// at now, by the venues' own times. It is not known when either quote has no
// source time, or a lacks the body of its type: such a quote is not fresh.
func (a Arbitrage) OldestQuoteAge(now time.Time) (time.Duration, bool) {
	var quotes [2]QuoteTimes
	switch {
	case a.Type == ArbitrageTypeFunding && a.Funding != nil:
		quotes = [2]QuoteTimes{a.Funding.Long.Quote, a.Funding.Short.Quote}
	case a.Type == ArbitrageTypeSpread && a.Spread != nil:
		quotes = [2]QuoteTimes{a.Spread.BuyQuote, a.Spread.SellQuote}
	default:
		return 0, false
	}
	var oldest time.Duration
	for _, q := range quotes {
		if q.SourceTime.IsZero() {
			return 0, false
		}
		oldest = max(oldest, now.Sub(q.SourceTime))
	}
	return oldest, true
}

// EntryTopUSD is what can be traded on both legs at the quoted prices going in,
// null when it is not known.
func (a Arbitrage) EntryTopUSD() decimal.NullDecimal {
	switch {
	case a.Type == ArbitrageTypeFunding && a.Funding != nil:
		return a.Funding.EntryTopUSD
	case a.Type == ArbitrageTypeSpread && a.Spread != nil:
		return a.Spread.EntryTopUSD
	}
	return decimal.NullDecimal{}
}

// NetEdge is what an opportunity offers after fees, in percent: a funding one's
// net APR, a spread one's net spread. It reports false when a lacks the body of
// its type.
func (a Arbitrage) NetEdge() (decimal.Decimal, bool) {
	switch {
	case a.Type == ArbitrageTypeFunding && a.Funding != nil:
		return a.Funding.Fees.NetAPRAfterFees, true
	case a.Type == ArbitrageTypeSpread && a.Spread != nil:
		return a.Spread.NetSpreadPct, true
	}
	return decimal.Zero, false
}
