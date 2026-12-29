package bybit

import (
	"fmt"
	"sync"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

// A unified account's margin mode is the whole account's, and its positions
// state none that means anything: CCXT reads none from them. So it is read from
// the account (GET /v5/account/info) and set on each position that a REST read
// returns (issue #352). A classic account states it on each position, as
// tradeMode. The stream's messages carry no mode, and whoever keeps the figures
// keeps the one a REST read gave.

// marginModeTTL is how long an answer of the account is used, a failed read
// included. The mode changes only when somebody changes it.
const marginModeTTL = time.Minute

// classicAccount is Bybit's unifiedMarginStatus of an account that is not
// unified.
const classicAccount = "1"

type marginMode struct {
	mu      sync.Mutex
	readAt  time.Time
	mode    string // "isolated" or "cross"; "" when not known
	classic bool   // each position states its own
}

// forget drops what is known, after a change of the account's mode.
func (m *marginMode) forget() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readAt = time.Time{}
}

// accountMarginMode is the account's margin mode, or classic for an account
// whose positions state their own. A mode that cannot be read is "": it is never
// assumed.
func (c *Client) accountMarginMode() (mode string, classic bool) {
	m := &c.margin
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.readAt.IsZero() && time.Since(m.readAt) < marginModeTTL {
		return m.mode, m.classic
	}
	m.readAt, m.mode, m.classic = time.Now(), "", false

	res := <-c.api.PrivateGetV5AccountInfo()
	if res.Err != nil {
		c.logger.Warn("read the account's margin mode", "error", res.Err)
		return "", false
	}
	result, _ := res.Value["result"].(map[string]any)
	if fmt.Sprint(result["unifiedMarginStatus"]) == classicAccount {
		m.classic = true
		return "", true
	}
	switch result["marginMode"] {
	case "ISOLATED_MARGIN":
		m.mode = "isolated"
	case "REGULAR_MARGIN", "PORTFOLIO_MARGIN":
		// In both, the whole account stands behind each position.
		m.mode = "cross"
	default:
		c.logger.Warn("the account states no margin mode Gembo knows", "margin_mode", result["marginMode"])
	}
	return m.mode, false
}

// withMarginMode sets the margin mode on each open position that states none.
func (c *Client) withMarginMode(positions []ccxt.Position) []ccxt.Position {
	var mode string
	var classic, read bool
	for i := range positions {
		p := &positions[i]
		if p.Contracts == nil || *p.Contracts == 0 || (p.MarginMode != nil && *p.MarginMode != "") {
			continue
		}
		if !read {
			mode, classic = c.accountMarginMode()
			read = true
		}
		stated := mode
		if classic {
			switch fmt.Sprint(p.Info["tradeMode"]) {
			case "0":
				stated = "cross"
			case "1":
				stated = "isolated"
			}
		}
		if stated != "" {
			p.MarginMode = &stated
		}
	}
	return positions
}
