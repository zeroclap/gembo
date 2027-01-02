package startup

import (
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/config"
)

func TestWebhookPolicyOfAnEnvironment(t *testing.T) {
	for env, loopback := range map[config.Env]bool{config.EnvDev: true, config.EnvCI: true, config.EnvProd: false, "staging": false} {
		p, err := WebhookPolicy(&config.Config{Env: env})
		if err != nil || p.AllowLoopback != loopback || len(p.Allowed) != 0 {
			t.Errorf("%s: %+v, %v", env, p, err)
		}
	}
}

func TestWebhookAllowedNetworks(t *testing.T) {
	t.Setenv("NOTIFICATIONS_ALLOWED_NETWORKS", "10.0.0.0/8, 192.168.1.5,fd00::/8")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	p, err := WebhookPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range p.Allowed {
		got = append(got, n.String())
	}
	if want := "10.0.0.0/8 192.168.1.5/32 fd00::/8"; strings.Join(got, " ") != want {
		t.Errorf("allowed %v, want %s", got, want)
	}

	cfg.Notifications.AllowedNetworks = []string{"everything"}
	if _, err := WebhookPolicy(cfg); err == nil || !strings.Contains(err.Error(), "NOTIFICATIONS_ALLOWED_NETWORKS") {
		t.Errorf("a bad network: %v", err)
	}
}
