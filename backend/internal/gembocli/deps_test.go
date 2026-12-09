package gembocli

import (
	"os/exec"
	"strings"
	"testing"
)

// TestTheCLIReachesNothingButTheAPI holds the claim in cmd/gembo/README.md:
// the binary has no database, Redis or venue access because it links none of
// their code. It reads the real dependency graph of the binary.
func TestTheCLIReachesNothingButTheAPI(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go tool is not in PATH")
	}
	out, err := exec.Command(goTool, "list", "-deps", "-f", "{{.ImportPath}}", "github.com/zeroclap/gembo/cmd/gembo").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	forbidden := []string{
		"github.com/zeroclap/gembo/internal/exchanges",
		"github.com/zeroclap/gembo/internal/store",
		"github.com/zeroclap/gembo/internal/pkg/orderguard",
		"github.com/zeroclap/gembo/internal/service",
		"github.com/ccxt/",
		"github.com/redis/",
		"github.com/jackc/pgx",
		"github.com/lib/pq",
	}
	for _, pkg := range strings.Fields(string(out)) {
		for _, f := range forbidden {
			if strings.HasPrefix(pkg, f) {
				t.Errorf("cmd/gembo links %s: the CLI must only call the API", pkg)
			}
		}
	}
}

// TestTheCLILogicLinksNoTerminalLibrary holds the claim in AGENTS.md: reading a
// password without echo needs the terminal, which only cmd/gembo touches, so
// that the logic stays testable with a fake and the tests need no terminal.
func TestTheCLILogicLinksNoTerminalLibrary(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go tool is not in PATH")
	}
	out, err := exec.Command(goTool, "list", "-deps", "-f", "{{.ImportPath}}", "github.com/zeroclap/gembo/internal/gembocli").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, pkg := range strings.Fields(string(out)) {
		if strings.HasPrefix(pkg, "golang.org/x/term") {
			t.Errorf("internal/gembocli links %s: only cmd/gembo reads the terminal", pkg)
		}
	}
}
