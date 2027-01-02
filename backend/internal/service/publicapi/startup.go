package publicapi

// public-api holds no secret, so its startup check is the other way round from
// internal/pkg/startup's: outside dev it refuses to start with one set. A host
// that serves the public is to hold nothing an account could be reached with,
// and a private environment file put there by mistake should stop it, not sit
// unread. That package is not used, since it links what such a secret is for.

import (
	"errors"
	"fmt"
	"strings"

	"github.com/zeroclap/gembo/internal/config"
)

// CheckStartup returns why public-api must not start, naming every setting at
// fault and never its value. Call it before connecting to anything.
func CheckStartup(cfg *config.Config) error {
	switch cfg.Env {
	case config.EnvDev:
		return nil
	case config.EnvCI, config.EnvProd:
	default:
		return fmt.Errorf("GEMBO_ENV must be %s, %s or %s, not %q",
			config.EnvDev, config.EnvCI, config.EnvProd, cfg.Env)
	}

	var set []string
	holds := func(name, value string) {
		if value != "" {
			set = append(set, name)
		}
	}
	holds("DATABASE_URL", cfg.Database.URL)
	holds("AUTH_JWT_SECRET", cfg.Auth.JWTSecret)
	holds("AUTH_ADMIN_JWT_SECRET", cfg.Auth.AdminJWTSecret)
	holds("CREDENTIALS_ENCRYPTION_KEY_BASE64", cfg.Security.CredentialsEncryptionKeyBase64)
	holds("NOTIFICATIONS_ENCRYPTION_KEY_BASE64", cfg.Security.NotificationsEncryptionKeyBase64)
	holds("TRANSFER_KEYS_PRIVATE_KEY_BASE64", cfg.Security.TransferKeysPrivateKeyBase64)
	for _, e := range cfg.Exchanges {
		id := strings.ToUpper(e.ID)
		holds(id+"_API_KEY", e.APIKey)
		holds(id+"_API_SECRET", e.Secret)
		holds(id+"_API_PASSPHRASE", e.Passphrase)
	}
	if len(set) == 0 {
		return nil
	}
	return errors.New("public-api holds no secret: unset " + strings.Join(set, ", ") +
		" (only GEMBO_ENV=" + string(config.EnvDev) + " accepts them)")
}
