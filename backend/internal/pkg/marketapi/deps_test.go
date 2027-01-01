package marketapi_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/zeroclap/gembo"

// linkedByHandlers are the packages of this module that the market handlers may
// link, and linkedByBooks what the order book add-on links besides. Anything
// else, and so every store, the order guard, the venue adapters, the services and
// the code of keys, accounts and sign-in, fails the test until someone has
// decided that a program that serves the public may hold it (issue #393).
var (
	linkedByHandlers = []string{
		"internal/domain",
		"internal/pkg/arbitrage",
		"internal/pkg/arbitrage/recommend",
		"internal/pkg/depth",
		"internal/pkg/envelope",
		"internal/pkg/fundinghistory",
		"internal/pkg/fundingtiming",
		"internal/pkg/marketapi",
		"pkg/rediskey",
	}
	linkedByBooks = []string{
		"internal/exchanges/base",
		"internal/exchanges/base/ccxtutil",
		"internal/exchanges/base/wsfeed",
		"internal/pkg/marketapi/books",
		"internal/pkg/pacer",
		"internal/pkg/pairbooks",
		"internal/pkg/redact",
	}
)

// neverLinked are libraries of Postgres and of sign-in.
var neverLinked = []string{
	"github.com/jackc/",
	"github.com/lib/pq",
	"github.com/golang-migrate/",
	"github.com/golang-jwt/",
}

// depsOf is what a package links, itself included, by the go tool's account.
func depsOf(t *testing.T, pkg string) []string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go tool is not in PATH")
	}
	out, err := exec.Command(goTool, "list", "-deps", "-f", "{{.ImportPath}}", pkg).CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	return strings.Fields(string(out))
}

// checkLinks fails for a package of this module that is linked and not allowed,
// for one that is allowed and no longer linked, so that the lists stay what is
// true, and for a library that is never to be linked.
func checkLinks(t *testing.T, pkg string, allowed, banned []string) {
	t.Helper()
	deps := depsOf(t, module+"/"+pkg)
	for _, dep := range deps {
		if own, ok := strings.CutPrefix(dep, module+"/"); ok && !slices.Contains(allowed, own) {
			t.Errorf("%s links %s, which a program that serves the public must not hold", pkg, own)
		}
		for _, b := range banned {
			if strings.HasPrefix(dep, b) {
				t.Errorf("%s links %s", pkg, dep)
			}
		}
	}
	for _, own := range allowed {
		if !slices.Contains(deps, module+"/"+own) {
			t.Errorf("%s no longer links %s: take it off the list", pkg, own)
		}
	}
}

// The handlers link no venue's code either: whoever builds them says which
// venues there are, and reads books for them or not.
func TestTheMarketHandlersLinkNoAccountsKeysOrdersOrPostgres(t *testing.T) {
	checkLinks(t, "internal/pkg/marketapi", linkedByHandlers, append([]string{"github.com/ccxt/"}, neverLinked...))
}

func TestTheBookAddOnLinksNoAccountsKeysOrdersOrPostgres(t *testing.T) {
	checkLinks(t, "internal/pkg/marketapi/books", append(slices.Clone(linkedByHandlers), linkedByBooks...), neverLinked)
}
