package domain

import "encoding/json"

// OfferAbsence says why a position holds no opportunity: the reason that
// `positions.snapshot` carries in place of one (issue #207, from the design in
// #205). A snapshot is either an Arbitrage as the API read it at create, or
// `{"absent": "<reason>"}`. It is never `{}`: an empty object cannot say whether
// there was no opportunity or whether none could be read.
type OfferAbsence string

const (
	// OfferGone is stored when the store held no opportunity for the pair, in the
	// position's direction and of its strategy, at create.
	OfferGone OfferAbsence = "gone"
	// OfferLookupFailed is stored when the opportunity could not be read at create:
	// the store failed, or what it held could not be used.
	OfferLookupFailed OfferAbsence = "lookup_failed"
)

// AbsentOffer is the snapshot of a position that was created with no
// opportunity behind it.
func AbsentOffer(why OfferAbsence) json.RawMessage {
	b, err := json.Marshal(struct {
		Absent OfferAbsence `json:"absent"`
	}{why})
	if err != nil { // a string cannot fail to marshal
		panic("domain: marshal an absent offer: " + err.Error())
	}
	return b
}

// OfferAbsenceOf reports why a stored snapshot holds no opportunity, or "" when
// it does not say: an opportunity, the `{}` that older positions hold, or
// anything that is not an object.
func OfferAbsenceOf(snapshot json.RawMessage) OfferAbsence {
	var s struct {
		Absent OfferAbsence `json:"absent"`
	}
	if json.Unmarshal(snapshot, &s) != nil {
		return ""
	}
	return s.Absent
}
