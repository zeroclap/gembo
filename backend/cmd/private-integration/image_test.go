package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/ciaccounts"
)

// .dockerignore keeps most test files out of the image, so the private tests can
// compile everywhere else and not there. This type-checks them with only the
// files the image has.
func TestTheImageCanCompileEachVenuesTests(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ignore, err := os.ReadFile(filepath.Join(root, ".dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, line := range strings.Split(string(ignore), "\n") {
		if name, ok := strings.CutPrefix(line, "!**/"); ok {
			kept[name] = true
		}
	}

	// An overlay that maps a file to "" builds as if the file did not exist.
	left := map[string]string{}
	args := []string{"vet", "-tags", "private_integration"}
	var packages []string
	for _, v := range ciaccounts.Venues {
		files, err := filepath.Glob(filepath.Join(root, "internal", "exchanges", v, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if !kept[filepath.Base(f)] {
				left[f] = ""
			}
		}
		packages = append(packages, "./internal/exchanges/"+v)
	}
	overlay, err := json.Marshal(map[string]any{"Replace": left})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "overlay.json")
	if err := os.WriteFile(path, overlay, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("go", append(append(args, "-overlay", path), packages...)...)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("the tests do not compile with the files .dockerignore keeps: %v\n%s", err, out)
	}
}
