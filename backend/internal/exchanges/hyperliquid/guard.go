package hyperliquid

import (
	"fmt"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

const positionsChannel = "clearinghouseState"

// positionGuard takes the position messages of an instance in place of CCXT.
type positionGuard struct {
	ccxt.IDerivedExchange
	api *ccxtpro.Hyperliquid
}

// guardPositions makes api answer its WatchPositions call without CCXT's handler
// of the message. CCXT 4.5.92 looks there for the calls that wait by walking the
// client's map of them without its lock, on the goroutine that reads the socket,
// while the next WatchPositions writes to it. Go ends the process when it sees
// that. A client's handler is fixed when the client is made, so this is done
// before api opens any.
func guardPositions(api *ccxtpro.Hyperliquid) {
	api.DerivedExchange = positionGuard{IDerivedExchange: api.DerivedExchange, api: api}
}

// HandleMessage gives the positions of a message to the call that waits for them,
// and leaves any other message to CCXT. One it cannot read, or that a handler
// panics on, fails the connection, and wsfeed replaces the session: read as an
// account with no positions, it would say that each of them closed.
func (g positionGuard) HandleMessage(client any, message any) {
	c, ok := client.(ccxt.ClientInterface)
	if !ok {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			c.Reject(ccxt.NetworkError(fmt.Sprintf("hyperliquid message: %v", r)))
		}
	}()
	frame, _ := message.(map[string]any)
	if channel, _ := frame["channel"].(string); channel != positionsChannel {
		g.IDerivedExchange.HandleMessage(client, message)
		return
	}
	data, _ := frame["data"].(map[string]any)
	state, _ := data["clearinghouseState"].(map[string]any)
	stated, ok := state["assetPositions"].([]any)
	if !ok {
		c.Reject(ccxt.NetworkError("hyperliquid message: it states no positions"))
		return
	}
	positions := make([]any, 0, len(stated))
	for _, p := range stated {
		positions = append(positions, ccxt.PositionToMap(g.api.ParsePosition(p)))
	}
	// The hash WatchPositions waits on when it is asked for every contract.
	c.Resolve(positions, positionsChannel+"::positions")
}
