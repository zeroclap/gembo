package startup

import (
	"errors"
	"fmt"
	"strings"

	"github.com/zeroclap/gembo/internal/config"
)

// CheckAdminAPI returns why admin-api (issue #398) must not start, naming every
// setting at fault and never its value. Outside config.EnvDev it needs a signing
// key of its own and holds no other secret but the database's: it signs no
// user's token, opens no exchange credential or webhook address, moves no money
// and holds no key of a venue. Call it before connecting to anything.
func CheckAdminAPI(c *config.Config) error {
	switch c.Env {
	case config.EnvDev:
		return nil
	case config.EnvCI, config.EnvProd:
	default:
		return fmt.Errorf("GEMBO_ENV must be %s, %s or %s, not %q",
			config.EnvDev, config.EnvCI, config.EnvProd, c.Env)
	}

	errs := []error{checkSigningSecret("AUTH_ADMIN_JWT_SECRET", c.Auth.AdminJWTSecret)}
	if c.Database.URL != "" {
		errs = append(errs, checkDatabaseURL(c.Database.URL))
	}
	var set []string
	holds := func(name, value string) {
		if value != "" {
			set = append(set, name)
		}
	}
	holds("AUTH_JWT_SECRET", c.Auth.JWTSecret)
	holds("CREDENTIALS_ENCRYPTION_KEY_BASE64", c.Security.CredentialsEncryptionKeyBase64)
	holds("NOTIFICATIONS_ENCRYPTION_KEY_BASE64", c.Security.NotificationsEncryptionKeyBase64)
	holds("TRANSFER_KEYS_PRIVATE_KEY_BASE64", c.Security.TransferKeysPrivateKeyBase64)
	for _, e := range c.Exchanges {
		id := strings.ToUpper(e.ID)
		holds(id+"_API_KEY", e.APIKey)
		holds(id+"_API_SECRET", e.Secret)
		holds(id+"_API_PASSPHRASE", e.Passphrase)
	}
	if len(set) > 0 {
		errs = append(errs, errors.New("admin-api holds no secret but its own: unset "+strings.Join(set, ", ")))
	}
	if err := errors.Join(errs...); err != nil {
		return refusal(c, err)
	}
	return nil
}
