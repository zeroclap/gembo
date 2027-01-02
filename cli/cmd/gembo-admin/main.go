// Command gembo-admin is the command line of Gembo's staff, a client of the
// admin API and of nothing else: the platform halt and the market data in Redis
// (issue #401). See README.md next to this file.
package main

import (
	"github.com/zeroclap/gembo/cli/internal/console"
	"github.com/zeroclap/gembo/cli/internal/gembocli"
)

func main() { console.Main(gembocli.RunAdmin) }
