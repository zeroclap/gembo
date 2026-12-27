package htx

import (
	"errors"
	"fmt"
	"maps"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// boundFields are the two fields of swap_query_elements, the venue's lowest and
// highest funding rate for a contract, that are added to the contract's raw
// reply. HTX holds them at one value where no market is behind a contract yet,
// which is the only thing it states that tells a pre-market contract
// (ccxtutil.TradingStatusOf).
var boundFields = []string{"funding_rate_floor", "funding_rate_cap"}

// contracts reads the contract list and, in a second call, the funding bounds of
// each, and adds the bounds to the contract's raw reply (issue #244). It fails
// when either call does. A contract the second call does not name is left
// without them, and so has no known trading status.
func (c *Client) contracts() ([]ccxt.MarketInterface, error) {
	raw, err := c.api.FetchMarkets()
	if err != nil {
		return nil, err
	}
	bounds, err := c.fundingBounds()
	if err != nil {
		return nil, fmt.Errorf("funding bounds: %w", err)
	}
	for i, m := range raw {
		info, ok := m.Info.(map[string]any)
		if !ok {
			continue
		}
		info = maps.Clone(info)
		maps.Copy(info, bounds[ccxtutil.DerefString(m.Id)])
		raw[i].Info = info
	}
	return raw, nil
}

// fundingBounds reads the bounds of every contract's funding rate, by the
// venue's contract code.
func (c *Client) fundingBounds() (map[string]map[string]any, error) {
	reply := <-c.api.ContractPublicGetLinearSwapApiV1SwapQueryElements(map[string]any{})
	if reply.Err != nil {
		return nil, reply.Err
	}
	rows, _ := reply.Value["data"].([]any)
	out := make(map[string]map[string]any, len(rows))
	for _, row := range rows {
		contract, _ := row.(map[string]any)
		fields := map[string]any{}
		for _, key := range boundFields {
			if v, ok := contract[key]; ok {
				fields[key] = v
			}
		}
		out[text(contract["contract_code"])] = fields
	}
	if len(out) == 0 {
		return nil, errNoContracts
	}
	return out, nil
}

// errNoContracts is a reply that names no contract.
var errNoContracts = errors.New("the reply holds no contract")
