package config

import (
	"fmt"

	"github.com/zeroclap/gembo/internal/pkg/webhook"
)

// WebhookPolicy is what a webhook may reach (issue #358): public addresses, the
// networks notifications.allowed_networks names, and in dev and ci this machine.
func (c *Config) WebhookPolicy() (webhook.Policy, error) {
	networks, err := webhook.ParseNetworks(c.Notifications.AllowedNetworks)
	if err != nil {
		return webhook.Policy{}, fmt.Errorf("notifications.allowed_networks (NOTIFICATIONS_ALLOWED_NETWORKS): %w", err)
	}
	return webhook.Policy{AllowLoopback: c.Env == EnvDev || c.Env == EnvCI, Allowed: networks}, nil
}
