package exchanges

import (
	"io"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/config"
)

// A registry built from a config that did not come from config.Load, as the
// tools build theirs, holds no inactive venue either.
func TestTheRegistryHoldsNoInactiveExchange(t *testing.T) {
	cfg := &config.Config{Exchanges: []config.ExchangeCfg{{ID: "bybit", Enabled: true}}}
	for _, id := range config.InactiveExchanges() {
		cfg.Exchanges = append(cfg.Exchanges, config.ExchangeCfg{ID: id, Enabled: true})
	}
	reg := BuildPublicRegistry(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if ids := reg.IDs(); !slices.Equal(ids, []string{"bybit"}) {
		t.Errorf("registry ids = %v, want only bybit", ids)
	}
}

// Nothing that runs can reach an inactive venue, because no command links its
// adapter.
func TestNoCommandLinksAnInactiveAdapter(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go tool is not in PATH")
	}
	for _, tags := range []string{"", "e2ereplay"} {
		out, err := exec.Command(goTool, "list", "-deps", "-tags", tags, "-f", "{{.ImportPath}}", "github.com/zeroclap/gembo/cmd/...").CombinedOutput()
		if err != nil {
			t.Fatalf("go list: %v\n%s", err, out)
		}
		deps := strings.Fields(string(out))
		if !slices.Contains(deps, "github.com/zeroclap/gembo/internal/exchanges/bybit") {
			t.Fatal("the commands do not link bybit's adapter: this test looks for the wrong packages")
		}
		for _, id := range config.InactiveExchanges() {
			if slices.Contains(deps, "github.com/zeroclap/gembo/internal/exchanges/"+id) {
				t.Errorf("a command links the adapter of %s, which is inactive (tags %q)", id, tags)
			}
		}
	}
}
