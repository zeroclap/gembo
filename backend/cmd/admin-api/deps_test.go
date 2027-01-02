package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/zeroclap/gembo"

// linked are the packages of this module that admin-api may link. Anything else
// fails the test until someone has decided that the program of staff may hold it
// (issue #398): the venue adapters, the order guard, the other services and what
// opens an exchange key are not on it.
var linked = []string{
	"cmd/admin-api",
	"internal/config",
	"internal/domain",
	"internal/pkg/apitoken",
	"internal/pkg/envelope",
	// The totals over all users, which the order guard's caps are held against:
	// read from the positions and the prices, by code that reaches no venue.
	"internal/pkg/guardusage",
	"internal/pkg/logger",
	"internal/pkg/notify",
	"internal/pkg/ordersize",
	"internal/pkg/redact",
	// The database's store and the startup checks bring these: the ciphers and
	// the webhook's address policy. admin-api is given no key for any of them
	// (startup.CheckAdminAPI).
	"internal/pkg/security",
	"internal/pkg/startup",
	"internal/pkg/transferkey",
	"internal/pkg/webhook",
	"internal/service/adminapi",
	"internal/store",
	"internal/store/postgres",
	"internal/store/redis",
	"internal/store/redismarket",
	"pkg/rediskey",
}

// neverLinked are the libraries of the exchanges, and what opens a transfer key.
var neverLinked = []string{
	"github.com/ccxt/",
	module + "/internal/pkg/transferkey/unseal",
}

// The binary halts and resumes, and holds nothing that could send an order or
// move money.
func TestAdminAPILinksNoExchangeOrderGuardOrOtherService(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go tool is not in PATH")
	}
	out, err := exec.Command(goTool, "list", "-deps", "-f", "{{.ImportPath}}", module+"/cmd/admin-api").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	deps := strings.Fields(string(out))
	for _, dep := range deps {
		if own, ok := strings.CutPrefix(dep, module+"/"); ok && !slices.Contains(linked, own) {
			t.Errorf("admin-api links %s, which the program of staff must not hold", own)
		}
		for _, b := range neverLinked {
			if strings.HasPrefix(dep, b) {
				t.Errorf("admin-api links %s", dep)
			}
		}
	}
	for _, own := range linked {
		if !slices.Contains(deps, module+"/"+own) {
			t.Errorf("admin-api no longer links %s: take it off the list", own)
		}
	}
}
