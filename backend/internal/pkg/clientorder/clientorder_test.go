package clientorder

import (
	"fmt"
	"strings"
	"testing"
)

func TestIDIsDerivedFromWhatTheOrderIsFor(t *testing.T) {
	base := ID("5b0f2c9e-1d4a-4f7e-9a53-0c6d7e8f9a10", "long", "open", 1)
	if again := ID("5b0f2c9e-1d4a-4f7e-9a53-0c6d7e8f9a10", "long", "open", 1); again != base {
		t.Errorf("the same order got %q and then %q", base, again)
	}

	// Every part of the key tells orders apart.
	seen := map[string]string{base: "base"}
	for name, id := range map[string]string{
		"position": ID("5b0f2c9e-1d4a-4f7e-9a53-0c6d7e8f9a11", "long", "open", 1),
		"leg":      ID("5b0f2c9e-1d4a-4f7e-9a53-0c6d7e8f9a10", "short", "open", 1),
		"action":   ID("5b0f2c9e-1d4a-4f7e-9a53-0c6d7e8f9a10", "long", "close", 1),
		"step":     ID("5b0f2c9e-1d4a-4f7e-9a53-0c6d7e8f9a10", "long", "open", 2),
	} {
		if other, dup := seen[id]; dup {
			t.Errorf("a different %s gave the ID of %s: %s", name, other, id)
		}
		seen[id] = name
	}
}

// The fields are joined with their lengths, so that no two keys make the same
// bytes.
func TestIDDoesNotConfuseFieldBoundaries(t *testing.T) {
	a := ID("ab", "c", "open", 1)
	b := ID("a", "bc", "open", 1)
	if a == b {
		t.Errorf("(ab, c) and (a, bc) gave the same ID %s", a)
	}
}

func TestIDFitsEveryVenue(t *testing.T) {
	positions := []string{"5b0f2c9e-1d4a-4f7e-9a53-0c6d7e8f9a10", "pos-1", "", strings.Repeat("x", 300)}
	for _, position := range positions {
		for _, leg := range []string{"long", "short"} {
			for _, action := range []string{"open", "close"} {
				for _, step := range []int{0, 1, 2, 17, 1000, 1 << 30} {
					id := ID(position, leg, action, step)
					if len(id) != Length {
						t.Errorf("%q has %d characters, want %d", id, len(id), Length)
					}
					for _, venue := range Venues() {
						if err := Check(venue, id); err != nil {
							t.Errorf("%s: %v", venue, err)
						}
					}
				}
			}
		}
	}
}

// What each venue takes, from its documentation: Aster newClientOrderId, Bybit
// orderLinkId, Binance newClientOrderId, OKX clOrdId, WhiteBIT clientOrderId.
// Hyperliquid's cloid is made of Gembo's own form of ID only.
func TestCheckFormatPerVenue(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	cases := []struct {
		venue, id string
		ok        bool
	}{
		{"aster", long(36), true},
		{"aster", long(37), false},
		{"aster", "A.b:c/d_e-f", true},
		{"aster", "with space", false},
		{"aster", "with#hash", false},

		{"bybit", long(36), true},
		{"bybit", long(37), false},
		{"bybit", "with-dash_and_underscore", true},
		{"bybit", "with.dot", false},
		{"bybit", "with space", false},

		{"binance", long(36), true},
		{"binance", long(37), false},
		{"binance", "A.b:c/d_e-f", true},
		{"binance", "with space", false},
		{"binance", "with#hash", false},

		{"okx", long(32), true},
		{"okx", long(33), false},
		{"okx", "Mixed1Case2", true},
		// OKX takes letters and digits and nothing else.
		{"okx", "with-dash", false},
		{"okx", "with_underscore", false},
		{"okx", "with.dot", false},

		{"hyperliquid", "g0123456789abcdef0123456789abcde", true},
		{"hyperliquid", "g0123456789abcdef0123456789abcd", false},
		{"hyperliquid", "a0123456789abcdef0123456789abcde", false},
		{"hyperliquid", "g0123456789ABCDEF0123456789abcde", false},
		{"hyperliquid", "0xe0123456789abcdef0123456789abcde", false},

		{"whitebit", long(32), true},
		{"whitebit", long(33), false},
		{"whitebit", "A.b-c_d", true},
		{"whitebit", "with space", false},
		{"whitebit", "with:colon", false},
		// The venue's own IDs of the orders it makes are none of Gembo's.
		{"whitebit", "liquidation_1_!", false},

		{"whitebit", "", false},
		{"aster", "", false},
		{"hyperliquid", "", false},
		{"bybit", "", false},
		{"binance", "", false},
		{"okx", "", false},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/%d chars/%q", c.venue, len(c.id), shorten(c.id)), func(t *testing.T) {
			err := Check(c.venue, c.id)
			if c.ok && err != nil {
				t.Errorf("refused: %v", err)
			}
			if !c.ok && err == nil {
				t.Error("accepted")
			}
		})
	}
}

func shorten(s string) string {
	if len(s) > 12 {
		return s[:12] + "..."
	}
	return s
}

func TestCheckRefusesAVenueWithNoFormat(t *testing.T) {
	if err := Check("htx", ID("p", "long", "open", 1)); err == nil {
		t.Error("an ID was accepted for a venue whose rules are not known")
	}
}
