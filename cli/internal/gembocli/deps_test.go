package gembocli

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// backendModule is the backend's module path. The CLI's own, github.com/zeroclap/gembo/cli,
// starts with it, so it is only ever matched with a slash after it, as a
// directory, or exactly.
const backendModule = "github.com/zeroclap/gembo"

// forbiddenPackages are what a client of the API must not link: any package of
// the backend (the venue adapters, the stores, the order guard and the services
// are all under it) and the libraries they stand on.
var forbiddenPackages = []string{
	backendModule + "/internal/",
	backendModule + "/pkg/",
	"github.com/ccxt/",
	"github.com/redis/",
	"github.com/jackc/pgx",
	"github.com/lib/pq",
}

func goTool(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go tool is not in PATH")
	}
	return path
}

func depsOf(t *testing.T, pkg string) []string {
	t.Helper()
	out, err := exec.Command(goTool(t), "list", "-deps", "-f", "{{.ImportPath}}", pkg).CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	return strings.Fields(string(out))
}

// binaries are the two command lines of this module.
var binaries = []string{"gembo", "gembo-admin"}

// TestTheCLIReachesNothingButTheAPI holds the claim in the README of each
// command: the binary has no database, Redis or venue access because it links
// none of their code. It reads the real dependency graph of the binary.
func TestTheCLIReachesNothingButTheAPI(t *testing.T) {
	for _, binary := range binaries {
		for _, pkg := range depsOf(t, "github.com/zeroclap/gembo/cli/cmd/"+binary) {
			for _, f := range forbiddenPackages {
				if strings.HasPrefix(pkg, f) {
					t.Errorf("cmd/%s links %s: the CLI must only call the API", binary, pkg)
				}
			}
		}
	}
}

// TestTheCLILogicLinksNoTerminalLibrary holds the claim in AGENTS.md: reading a
// password without echo needs the terminal, which only internal/console touches,
// for the entry points, so that the logic stays testable with a fake and the
// tests need no terminal.
func TestTheCLILogicLinksNoTerminalLibrary(t *testing.T) {
	for _, pkg := range depsOf(t, "github.com/zeroclap/gembo/cli/internal/gembocli") {
		if strings.HasPrefix(pkg, "golang.org/x/term") {
			t.Errorf("internal/gembocli links %s: only internal/console reads the terminal", pkg)
		}
	}
}

// TestTheCLIModuleRequiresNothingFromTheBackend holds what moving the CLI into
// a module of its own is for (issue #114): the module graph, and not only the
// import graph above, shows that the CLI does not depend on the backend. A
// requirement of the backend's module, or a replace that points at it or at a
// directory, would bring its code back.
func TestTheCLIModuleRequiresNothingFromTheBackend(t *testing.T) {
	out, err := exec.Command(goTool(t), "mod", "edit", "-json").CombinedOutput()
	if err != nil {
		t.Fatalf("go mod edit -json: %v\n%s", err, out)
	}
	var mod struct {
		Module  struct{ Path string }
		Require []struct{ Path string }
		Replace []struct{ Old, New struct{ Path string } }
	}
	if err := json.Unmarshal(out, &mod); err != nil {
		t.Fatalf("go mod edit -json: %v\n%s", err, out)
	}
	if mod.Module.Path != backendModule+"/cli" {
		t.Fatalf("module path = %q, want %q", mod.Module.Path, backendModule+"/cli")
	}
	// The backend's module path is a prefix of this module's, so a requirement
	// is judged by the path itself and not by its start.
	for _, r := range mod.Require {
		if r.Path == backendModule || strings.HasPrefix(r.Path, backendModule+"/") {
			t.Errorf("go.mod requires %s: the CLI must not depend on the backend", r.Path)
		}
	}
	for _, r := range mod.Replace {
		if r.Old.Path == backendModule || strings.HasPrefix(r.Old.Path, backendModule+"/") ||
			strings.HasPrefix(r.New.Path, ".") || strings.HasPrefix(r.New.Path, "/") {
			t.Errorf("go.mod replaces %s with %s: the CLI must not reach into the checkout", r.Old.Path, r.New.Path)
		}
	}
}
