// Package clientorder derives the client order ID that every order Gembo sends
// carries, and checks it against what each venue accepts (issue #67).
//
// An order is otherwise known only by the ID the venue returns. If the call
// fails after the venue accepted the order, which a timeout, a dropped
// connection or a reply that does not parse all do, Gembo has no way to say
// whether the order exists. With a client order ID chosen before the call, the
// order can be asked for by that ID, and a second send with the same ID is
// refused by the venue as a duplicate.
//
// WhiteBIT keeps an ID unique only among open orders, so it refuses no second
// send of a filled order's ID: its adapter never says that an order does not
// exist, and nothing is sent there twice (internal/exchanges/whitebit).
//
// The ID is derived from what the order is for: the same position, leg, action
// and step always give the same ID, and no other order does. position-manager
// stores it on the order's record before the order is sent.
//
// One ID has to fit every venue. Bybit's orderLinkId takes up to 36 letters,
// digits, "-" and "_"; Aster's and Binance's newClientOrderId up to 36 of
// [A-Za-z0-9.:/_-]; OKX's clOrdId up to 32 letters and digits, and nothing else;
// WhiteBIT's clientOrderId letters, digits, ".", "-" and "_", with 32 of them
// recommended and no longest length stated.
// Hyperliquid's cloid is a number of 32 hex digits, which its adapter makes of
// this package's own form of ID, and back, and of no other.
// The ID is therefore "g" and 31 lower-case hex digits: 32 characters, inside
// the narrowest of them. It is a hash, so it says nothing by itself; the order's
// record holds the position, leg, action and step it came from.
package clientorder

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Length is the length of every ID this package derives.
const Length = 32

// prefix marks an ID as Gembo's in a venue's order list.
const prefix = "g"

// ID returns the client order ID of the order for this position, leg ("long" or
// "short"), action ("open" or "close") and step. A step counts the orders of
// one leg and action of one position from 1.
func ID(positionID, leg, action string, step int) string {
	// Length-prefixed, so that no two tuples can join to the same bytes.
	h := sha256.New()
	for _, field := range []string{positionID, leg, action, strconv.Itoa(step)} {
		h.Write([]byte(strconv.Itoa(len(field)) + ":" + field + ";"))
	}
	return prefix + hex.EncodeToString(h.Sum(nil))[:Length-len(prefix)]
}

// format is what one venue accepts as a client order ID.
type format struct {
	// field is the venue's name for it, as the venue's documentation spells it.
	field  string
	maxLen int
	valid  *regexp.Regexp
}

// formats are taken from the venues' documentation. They have not been checked
// against a real account: see internal/exchanges/base/privatetest.
var formats = map[string]format{
	"aster":       {field: "newClientOrderId", maxLen: 36, valid: regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)},
	"bybit":       {field: "orderLinkId", maxLen: 36, valid: regexp.MustCompile(`^[A-Za-z0-9_-]+$`)},
	"binance":     {field: "newClientOrderId", maxLen: 36, valid: regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)},
	"hyperliquid": {field: "cloid", maxLen: Length, valid: regexp.MustCompile(`^g[0-9a-f]{31}$`)},
	"okx":         {field: "clOrdId", maxLen: 32, valid: regexp.MustCompile(`^[A-Za-z0-9]+$`)},
	"whitebit":    {field: "clientOrderId", maxLen: 32, valid: regexp.MustCompile(`^[A-Za-z0-9._-]+$`)},
}

// Venues returns the venues that have a format, sorted.
func Venues() []string {
	return []string{"aster", "binance", "bybit", "hyperliquid", "okx", "whitebit"}
}

// Check returns an error when venue would not take id as a client order ID. A
// venue with no format is an error too: nothing is sent to a venue whose rules
// are not known.
func Check(venue, id string) error {
	f, ok := formats[venue]
	if !ok {
		return fmt.Errorf("client order ID: no format known for venue %q", venue)
	}
	switch {
	case id == "":
		return fmt.Errorf("client order ID: empty, %s needs one", f.field)
	case len(id) > f.maxLen:
		return fmt.Errorf("client order ID %q: %d characters, %s takes at most %d", id, len(id), f.field, f.maxLen)
	case !f.valid.MatchString(id):
		return fmt.Errorf("client order ID %q: %s takes only %s", id, f.field, describe(f.valid))
	}
	return nil
}

func describe(re *regexp.Regexp) string {
	return strings.TrimSuffix(strings.TrimPrefix(re.String(), "^"), "+$")
}
