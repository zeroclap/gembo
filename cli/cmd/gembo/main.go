// Command gembo is the operator's command line for Gembo's API: sign-in,
// exchange keys and balances, market data, opportunities, positions, flatten,
// P&L, health, and named APIs. Staff's commands are gembo-admin's.
// See README.md next to this file.
package main

import (
	"github.com/zeroclap/gembo/cli/internal/console"
	"github.com/zeroclap/gembo/cli/internal/gembocli"
)

func main() { console.Main(gembocli.Run) }
