package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/zeroclap/gembo"

// linked are the packages of this module that public-api may link. Anything
// else fails the test until someone has decided that a program anyone can reach
// may hold it (issue #393): every store but the market data reader, the venue
// adapters, the order guard, the other services and the code of keys, accounts
// and sign-in are not on it.
var linked = []string{
	"cmd/public-api",
	"internal/config",
	"internal/domain",
	"internal/pkg/arbitrage",
	"internal/pkg/arbitrage/recommend",
	"internal/pkg/depth",
	"internal/pkg/envelope",
	"internal/pkg/fundinghistory",
	"internal/pkg/fundingtiming",
	"internal/pkg/logger",
	"internal/pkg/marketapi",
	"internal/service/publicapi",
	"internal/store/redismarket",
	"pkg/rediskey",
}

// neverLinked are the libraries of Postgres, of sign-in and of the exchanges.
var neverLinked = []string{
	"github.com/jackc/",
	"github.com/lib/pq",
	"github.com/golang-migrate/",
	"github.com/golang-jwt/",
	"github.com/ccxt/",
}

// The binary reads Redis and answers, and holds nothing that could do more.
func TestPublicAPILinksNoAccountsKeysOrdersExchangesOrPostgres(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go tool is not in PATH")
	}
	out, err := exec.Command(goTool, "list", "-deps", "-f", "{{.ImportPath}}", module+"/cmd/public-api").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	deps := strings.Fields(string(out))
	for _, dep := range deps {
		if own, ok := strings.CutPrefix(dep, module+"/"); ok && !slices.Contains(linked, own) {
			t.Errorf("public-api links %s, which a program that serves the public must not hold", own)
		}
		for _, b := range neverLinked {
			if strings.HasPrefix(dep, b) {
				t.Errorf("public-api links %s", dep)
			}
		}
	}
	for _, own := range linked {
		if !slices.Contains(deps, module+"/"+own) {
			t.Errorf("public-api no longer links %s: take it off the list", own)
		}
	}
}
