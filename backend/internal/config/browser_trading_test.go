package config

import (
	"os"
	"path/filepath"
	"testing"
)

// The browser order switch (issue #396) is off unless something says otherwise:
// no configuration file, and the committed one.
func TestBrowserTradingIsOffByDefault(t *testing.T) {
	t.Setenv("GEMBO_BROWSER_TRADING", "")
	for name, path := range map[string]string{"no file": "", "committed": "../../configs/config.yaml"} {
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.Server.BrowserTrading {
			t.Errorf("%s: browser trading is on", name)
		}
	}
}

func TestBrowserTradingEnvOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("server:\n  browser_trading: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]bool{"": true, "true": true, "1": true, "false": false, "0": false, "yes": false} {
		t.Setenv("GEMBO_BROWSER_TRADING", value)
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if cfg.Server.BrowserTrading != want {
			t.Errorf("GEMBO_BROWSER_TRADING=%q over a file that says true: on = %t, want %t",
				value, cfg.Server.BrowserTrading, want)
		}
	}
}
