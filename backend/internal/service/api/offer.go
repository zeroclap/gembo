package api

// The offer of a new position (issue #209): the API reads it itself, with one
// keyed read, holds the operator's bounds against that read and never against
// what the client echoes, and stores what it read (domain.OfferRecord).

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// maxShownOfferBytes bounds the client's echo of an offer, which is stored. An
	// opportunity is a few KB.
	maxShownOfferBytes = 32 << 10
	// maxOfferVersionBytes is far above the length of a version.
	maxOfferVersionBytes = 64
)

const (
	codeInvalidOffer       = "invalid_offer"
	codeInvalidMinEdge     = "invalid_min_edge"
	codeInvalidMaxOfferAge = "invalid_max_offer_age"
)

// offerEcho is what the client says it showed the operator.
type offerEcho struct {
	Key     string            `json:"key"`
	Version string            `json:"version"`
	Shown   *domain.Arbitrage `json:"shown"`
}

// offerBounds is the least the operator accepts of the offer the API reads.
type offerBounds struct {
	edge *decimal.Decimal // net APR after fees, or net spread, by the strategy
	age  time.Duration    // of the older quote; 0 = none
}

func (b offerBounds) given() bool { return b.edge != nil || b.age > 0 }

// openRefusal is why an open is refused. No position is made of it.
type openRefusal struct {
	status  int
	code    string
	message string
	details []openPreflightItem
	// rule is the check that refused the trade, which POST /v1/deals keeps as a
	// refused deal; "" of a request that was refused for anything else.
	rule domain.NotSentRule
	// budget is set when the books could not be asked for: the reply says when.
	budget *depthRefused
}

func (r *openRefusal) write(w http.ResponseWriter) {
	if r.budget != nil {
		writeDepthRefused(w, r.budget)
		return
	}
	writeErrDetails(w, r.status, r.code, r.message, r.details)
}

func badOffer(code, message string) *openRefusal {
	return &openRefusal{status: http.StatusBadRequest, code: code, message: message}
}

// edgeBound names the edge of a strategy and the field that bounds it.
func edgeBound(kind domain.ArbitrageType) (name, field string) {
	if kind == domain.ArbitrageTypeSpread {
		return "net spread", "min_net_spread"
	}
	return "net APR after fees", "min_net_apr"
}

// parseOfferBounds reads the bounds of a create of one strategy. A bound that is
// given is one: an empty string is refused and not taken as "no minimum".
func parseOfferBounds(req createPositionRequest, kind domain.ArbitrageType) (offerBounds, *openRefusal) {
	var b offerBounds
	value, other, otherField := req.MinNetAPR, req.MinNetSpread, "min_net_spread"
	if kind == domain.ArbitrageTypeSpread {
		value, other, otherField = req.MinNetSpread, req.MinNetAPR, "min_net_apr"
	}
	_, field := edgeBound(kind)
	if other != nil {
		return b, badOffer(codeInvalidMinEdge, fmt.Sprintf(
			"%s does not fit a %s position (one with target_spread_pct or stop_loss_spread_pct is a spread position): use %s", otherField, kind, field))
	}
	if value != nil {
		d, err := decimal.NewFromString(*value)
		if err != nil {
			return b, badOffer(codeInvalidMinEdge, field+" must be a number, in percent")
		}
		b.edge = &d
	}
	if ms := req.MaxOfferAgeMs; ms != nil {
		if *ms <= 0 || *ms > int64(math.MaxInt64/time.Millisecond) {
			return b, badOffer(codeInvalidMaxOfferAge, "max_offer_age_ms must be a positive number of milliseconds")
		}
		b.age = time.Duration(*ms) * time.Millisecond
	}
	return b, nil
}

// checkOfferEcho refuses an echo that is not of the trade the request opens.
func checkOfferEcho(e *offerEcho, key string) *openRefusal {
	if e == nil {
		return nil
	}
	switch {
	case e.Key != key:
		return badOffer(codeInvalidOffer, fmt.Sprintf("offer.key is %q, and the request opens %q", e.Key, key))
	case e.Version == "" || len(e.Version) > maxOfferVersionBytes:
		return badOffer(codeInvalidOffer, "offer.version must be the version of the offer that was shown")
	case e.Shown == nil:
		return nil
	case e.Shown.Key() != key:
		return badOffer(codeInvalidOffer, "offer.shown is not the opportunity that offer.key names")
	}
	if b, err := json.Marshal(e.Shown); err != nil || len(b) > maxShownOfferBytes {
		return badOffer(codeInvalidOffer, fmt.Sprintf("offer.shown is more than %d bytes", maxShownOfferBytes))
	}
	return nil
}

// check holds the bounds against what the API read, at the time it read it.
func (b offerBounds) check(a domain.Arbitrage, now time.Time) *openRefusal {
	refuse := func(code, field, message, have, want string) *openRefusal {
		message += "; no position was created"
		return &openRefusal{status: http.StatusConflict, code: code, message: message, rule: domain.RuleOffer,
			details: []openPreflightItem{{Code: code, Field: field, Message: message, Have: have, Want: want}}}
	}
	if b.age > 0 {
		const field = "max_offer_age_ms"
		want := strconv.FormatInt(b.age.Milliseconds(), 10)
		age, known := a.OldestQuoteAge(now)
		if !known {
			return refuse(domain.CodeOfferStale, field, "the age of the opportunity's quotes is not known, and the request requires at most "+b.age.String(), "", want)
		}
		if age > b.age {
			return refuse(domain.CodeOfferStale, field,
				fmt.Sprintf("the older quote of the opportunity is %s old, more than %s %s", age.Round(time.Millisecond), field, want),
				strconv.FormatInt(age.Milliseconds(), 10), want)
		}
	}
	if b.edge != nil {
		name, field := edgeBound(a.Type)
		have, ok := a.NetEdge()
		if !ok || have.LessThan(*b.edge) {
			return refuse(domain.CodeEdgeBelowMinimum, field,
				fmt.Sprintf("the %s is %s%%, below %s %s", name, have, field, b.edge), have.String(), b.edge.String())
		}
	}
	return nil
}

// offerDrift says how far what the client showed is from what was read; read is
// nil when there was nothing to read.
func offerDrift(shown, read *domain.Arbitrage, now time.Time) *domain.OfferDrift {
	ageMs := func(a *domain.Arbitrage) *int64 {
		age, known := a.OldestQuoteAge(now)
		if !known {
			return nil
		}
		ms := age.Milliseconds()
		return &ms
	}
	d := &domain.OfferDrift{ShownAgeMs: ageMs(shown)}
	if read == nil {
		return d
	}
	d.ReadAgeMs = ageMs(read)
	have, haveOK := read.NetEdge()
	was, wasOK := shown.NetEdge()
	if !haveOK || !wasOK {
		return d
	}
	if delta := decimal.NewNullDecimal(have.Sub(was)); read.Type == domain.ArbitrageTypeSpread {
		d.NetSpreadDelta = delta
	} else {
		d.NetAPRDelta = delta
	}
	return d
}

// offerSnapshot reads the opportunity a new position is opened on, with one keyed
// read (issue #207): the one of the position's own strategy, in its own
// direction. The strategy comes from the request, so a spread position never
// reads a funding opportunity, whatever the read does. It returns what a deal
// keeps of it, and why the open is refused, if it is: a refused deal keeps the
// same.
//
// Only a bound that the request names refuses. Without one, an opportunity that
// is not there is stored as gone and one that could not be read as
// lookup_failed, and the create goes on, as it does for a pair nobody lists: a
// Redis error does not decide whether an operator can open a position.
func (h *Handler) offerSnapshot(ctx context.Context, p *domain.Position, echo *offerEcho, bounds offerBounds) (domain.OfferRecord, *openRefusal) {
	long, short := p.LongExchangeID, p.ShortExchangeID
	arb, err := h.arbitrageFor(ctx, p.ArbitrageType, p.Symbol, long, short)
	now := time.Now().UTC()
	record := domain.OfferRecord{Offer: domain.Offer{
		Schema: domain.OfferSchemaV1,
		Key:    domain.OpportunityKey(p.ArbitrageType, p.Symbol, long, short),
		ReadAt: now,
	}}
	var refused *openRefusal
	switch {
	case err != nil:
		slog.Warn("read the opportunity of a new position",
			"strategy", p.ArbitrageType, "symbol", p.Symbol,
			"long_exchange", long, "short_exchange", short, "error", err)
		if bounds.given() {
			refused = &openRefusal{status: http.StatusServiceUnavailable, code: domain.CodeOfferUnavailable, rule: domain.RuleOffer,
				message: "the opportunity could not be read, so what the request requires of it cannot be checked; no position was created"}
		}
		record.Absent = domain.OfferLookupFailed
	case arb == nil:
		if bounds.given() {
			refused = &openRefusal{status: http.StatusConflict, code: domain.CodeOfferGone, rule: domain.RuleOffer,
				message: fmt.Sprintf("there is no %s opportunity for the pair in this direction now; no position was created", p.ArbitrageType)}
		}
		record.Absent = domain.OfferGone
	default:
		refused = bounds.check(*arb, now)
		record.Arbitrage, record.Version = arb, arb.Version
	}
	if echo != nil && echo.Shown != nil && echo.Version != record.Version {
		record.Shown = &domain.Offer{Schema: domain.OfferSchemaV1, Key: echo.Key, Version: echo.Version, Arbitrage: echo.Shown}
		record.Drift = offerDrift(echo.Shown, arb, now)
	}
	return record, refused
}
