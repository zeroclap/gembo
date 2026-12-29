package config

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestLoadRefusesAnInactiveExchange(t *testing.T) {
	for _, id := range InactiveExchanges() {
		path := filepath.Join(t.TempDir(), "config.yaml")
		write := func(enabled string) {
			t.Helper()
			yaml := "exchanges:\n  - id: bybit\n    enabled: true\n  - id: " + id + "\n    enabled: " + enabled + "\n"
			if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		refused := func(how string) {
			t.Helper()
			if _, err := Load(path); err == nil || !strings.Contains(err.Error(), id+" is inactive") {
				t.Errorf("%s enabled by %s: err = %v, want it refused by name", id, how, err)
			}
		}

		t.Setenv("EXCHANGES", "")
		write("true")
		refused("the YAML")

		write("false")
		if _, err := Load(path); err != nil {
			t.Errorf("%s listed and disabled: %v", id, err)
		}

		t.Setenv("EXCHANGES", "bybit,"+id)
		refused("EXCHANGES over the YAML")
		path = ""
		refused("EXCHANGES alone")
	}
}

func TestTheCommittedConfigEnablesNoInactiveExchange(t *testing.T) {
	t.Setenv("EXCHANGES", "")
	if _, err := Load("../../configs/config.yaml"); err != nil {
		t.Fatal(err)
	}
}

// The Makefile chooses venues by their files, so it needs the list too.
func TestTheMakefileListsTheInactiveExchanges(t *testing.T) {
	raw, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^INACTIVE_EXCHANGES := (.*)$`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("the Makefile has no INACTIVE_EXCHANGES")
	}
	if got := strings.Fields(string(m[1])); !slices.Equal(got, InactiveExchanges()) {
		t.Errorf("INACTIVE_EXCHANGES = %v, want %v", got, InactiveExchanges())
	}
}
