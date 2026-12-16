// Package dealevent makes the events of a deal's timeline (issue #210), for the
// api and position-manager. It has two rules that no writer has to remember.
//
// A payload holds no key, secret or token: every string in it, the actor's
// included, has its URLs cut down to scheme and host, because a CCXT error can
// name a private stream's URL with its listen key in it, or a signed request with
// its signature.
//
// An event never fails the write it goes with. That write is a position's state,
// after an order perhaps, and the database refuses a payload over its cap and a
// NUL character in one. So text is cut short, NULs are dropped, an exit snapshot
// that is too big loses the offer's detail and then the offer, and anything that
// is still too big is replaced with {"truncated": true}.
package dealevent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

const (
	// maxTextBytes is how much of one string of a payload is kept.
	maxTextBytes = 1000
	// maxPayloadBytes is the most a payload's JSON may be. The database's cap is
	// 8 KB of jsonb, which is somewhat bigger than its text.
	maxPayloadBytes = 6000
)

var truncated = json.RawMessage(`{"truncated":true}`)

// Actor is a as it may be stored: the client it names, which a request chose, is
// redacted and cut short.
func Actor(a domain.Actor) domain.Actor {
	a.Client = Cut(clean(a.Client), domain.MaxActorClientBytes)
	return a
}

// New is an event of the deal of p, as of now.
func New(p *domain.Position, kind domain.DealEventKind, actor domain.Actor, payload any) domain.DealEvent {
	return domain.DealEvent{
		UserID:     p.UserID,
		PositionID: p.ID,
		At:         time.Now().UTC(),
		Kind:       kind,
		Actor:      Actor(actor),
		V:          domain.DealEventVersion,
		Payload:    Payload(payload),
	}
}

// OfDeal is an event of a deal that has no position, as of now.
func OfDeal(d *domain.Deal, kind domain.DealEventKind, actor domain.Actor, payload any) domain.DealEvent {
	e := New(&domain.Position{UserID: d.UserID}, kind, actor, payload)
	e.DealID = d.ID
	return e
}

// Payload is v as the JSON payload of an event, under the two rules of this
// package. A nil v is {}.
func Payload(v any) json.RawMessage {
	if v == nil {
		return json.RawMessage(`{}`)
	}
	b := encode(v)
	for _, smaller := range []func(any) (any, bool){withoutOfferDetail, withoutOffer} {
		if len(b) <= maxPayloadBytes {
			return b
		}
		if s, ok := smaller(v); ok {
			v = s
			b = encode(v)
		}
	}
	if len(b) <= maxPayloadBytes {
		return b
	}
	return truncated
}

// encode is v as JSON with every string redacted, cut short and without NULs.
func encode(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return mustMarshal(map[string]string{"encode_error": fmt.Sprintf("%T: %v", v, err)})
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return mustMarshal(map[string]string{"encode_error": fmt.Sprintf("%T: %v", v, err)})
	}
	return mustMarshal(scrub(tree))
}

func mustMarshal(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return truncated
	}
	return b
}

func scrub(v any) any {
	switch t := v.(type) {
	case string:
		return Cut(clean(t), maxTextBytes)
	case []any:
		for i := range t {
			t[i] = scrub(t[i])
		}
	case map[string]any:
		for k := range t {
			t[k] = scrub(t[k])
		}
	}
	return v
}

// clean drops what may not be stored: the path and query of a URL, and NULs.
func clean(s string) string {
	return ccxtutil.RedactURLs(strings.ReplaceAll(s, "\x00", ""))
}

// Cut is at most n bytes of s, ending on a whole character, with "..." where
// something was left out.
func Cut(s string, n int) string {
	const more = "..."
	if len(s) <= n {
		return s
	}
	if n <= len(more) {
		return more[:n]
	}
	end := n - len(more)
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + more
}

// exitOf is the exit snapshot inside a payload, and how to put another in its
// place.
func exitOf(v any) (domain.ExitSnapshot, func(domain.ExitSnapshot) any, bool) {
	switch t := v.(type) {
	case domain.ExitSnapshot:
		return t, func(s domain.ExitSnapshot) any { return s }, true
	case domain.CloseRequestedEvent:
		if t.Exit == nil {
			return domain.ExitSnapshot{}, nil, false
		}
		return *t.Exit, func(s domain.ExitSnapshot) any { t.Exit = &s; return t }, true
	}
	return domain.ExitSnapshot{}, nil, false
}

// withoutOfferDetail drops what is long in an exit snapshot's offer and says
// little about the exit: what the pair paid, and the payments of one loop.
func withoutOfferDetail(v any) (any, bool) {
	s, put, ok := exitOf(v)
	if !ok || s.Offer == nil || s.Offer.Arbitrage == nil || s.Offer.Arbitrage.Funding == nil {
		return v, false
	}
	offer, arb, funding := *s.Offer, *s.Offer.Arbitrage, *s.Offer.Arbitrage.Funding
	funding.History, funding.FullLoop.Payments = nil, nil
	arb.Funding = &funding
	offer.Arbitrage = &arb
	s.Offer = &offer
	return put(s), true
}

func withoutOffer(v any) (any, bool) {
	s, put, ok := exitOf(v)
	if !ok || s.Offer == nil {
		return v, false
	}
	s.Offer = nil
	s.Unavailable = strings.TrimPrefix(s.Unavailable+"; the offer is too large to store", "; ")
	return put(s), true
}
