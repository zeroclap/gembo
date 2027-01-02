// Package startup holds what a binary is refused to start with: missing,
// published or unusable secrets. It is apart from internal/config so that a
// program that holds no secret, as public-api does, reads the configuration
// without linking the database, cipher and transfer key code these checks need.
package startup

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/pkg/security"
	"github.com/zeroclap/gembo/internal/pkg/transferkey"
)

// Values this repository has published, so anyone knows them. Only EnvDev
// accepts them.
const (
	// publishedJWTSecret was once the default. Nothing uses it; it is kept to
	// be refused.
	publishedJWTSecret  = "gembo-dev-secret-change-in-production"
	devDatabasePassword = "gembo" // deployments/docker-compose.yml
)

// minJWTSecretBytes is the smallest key HS256 should be used with (RFC 7518).
const minJWTSecretBytes = 32

// Needs says which sensitive settings a binary uses. It is held only to those.
type Needs struct {
	JWTSecret     bool // signs and verifies login tokens
	Database      bool // connects to PostgreSQL when database.url is set
	CredentialKey bool // reads or writes exchange credentials
	// NotificationKey is that it reads or writes the addresses of webhooks
	// (issue #358).
	NotificationKey bool
	// SealsTransferKeys is that it stores keys which may move money, sealed with
	// the public key, and OpensTransferKeys that it opens them with the private
	// one, which it needs only while the transfer guard is not off (issue #384).
	// The first must not hold the private key.
	SealsTransferKeys bool
	OpensTransferKeys bool
}

// Check returns why a binary with these needs must not start, naming every
// setting at fault and never its value. Call it before connecting to anything.
func Check(c *config.Config, needs Needs) error {
	switch c.Env {
	case config.EnvDev:
		return nil
	case config.EnvCI, config.EnvProd:
	default:
		return fmt.Errorf("GEMBO_ENV must be %s, %s or %s, not %q",
			config.EnvDev, config.EnvCI, config.EnvProd, c.Env)
	}

	var errs []error
	if needs.JWTSecret {
		errs = append(errs, checkJWTSecret(c.Auth.JWTSecret))
		// The admin API's key signs the tokens that halt the platform: the API
		// that signs users' must not be able to (issue #398).
		if c.Auth.AdminJWTSecret != "" {
			errs = append(errs, errors.New("AUTH_ADMIN_JWT_SECRET is set: only admin-api may hold it"))
		}
	}
	if needs.Database && c.Database.URL != "" {
		errs = append(errs, checkDatabaseURL(c.Database.URL))
	}
	if needs.CredentialKey {
		errs = append(errs, checkCredentialKey(c.Security.CredentialsEncryptionKeyBase64))
	}
	if needs.NotificationKey {
		errs = append(errs, checkNotificationKey(c.Security.NotificationsEncryptionKeyBase64,
			c.Security.CredentialsEncryptionKeyBase64))
	}
	if needs.SealsTransferKeys {
		errs = append(errs, checkTransferPublicKey(c.Security.TransferKeysPublicKeyBase64,
			c.Security.TransferKeysPrivateKeyBase64))
	}
	if needs.OpensTransferKeys {
		errs = append(errs, checkTransferPrivateKey(c.Security.TransferKeysPrivateKeyBase64,
			c.TransferGuard.Mode != "" && c.TransferGuard.Mode != "off"))
	}
	if err := errors.Join(errs...); err != nil {
		return refusal(c, err)
	}
	return nil
}

// SetEphemeralJWTSecret gives a config.EnvDev configuration without a JWT
// secret a random one, which lasts as long as the process, and reports whether
// it did. Elsewhere a missing secret stays missing, for Check to refuse.
func SetEphemeralJWTSecret(c *config.Config) bool {
	return setEphemeral(c, &c.Auth.JWTSecret)
}

// SetEphemeralAdminJWTSecret is SetEphemeralJWTSecret for admin-api's key.
func SetEphemeralAdminJWTSecret(c *config.Config) bool {
	return setEphemeral(c, &c.Auth.AdminJWTSecret)
}

func setEphemeral(c *config.Config, secret *string) bool {
	if c.Env != config.EnvDev || *secret != "" {
		return false
	}
	random := make([]byte, minJWTSecretBytes)
	rand.Read(random) // never returns an error
	*secret = string(random)
	return true
}

// storedCredentials is what CheckStoredCredentials reads from the database.
type storedCredentials interface {
	CountUnencryptedExchangeCredentials(ctx context.Context) (int, error)
}

// CheckStoredCredentials returns an error when, outside config.EnvDev, the
// database holds an exchange credential that is not encrypted, or cannot be
// asked. Call it after the migrations.
func CheckStoredCredentials(ctx context.Context, c *config.Config, db storedCredentials) error {
	if c.Env == config.EnvDev {
		return nil
	}
	n, err := db.CountUnencryptedExchangeCredentials(ctx)
	if err != nil {
		return fmt.Errorf("check stored exchange credentials: %w", err)
	}
	if n > 0 {
		return refusal(c, fmt.Errorf("exchange_credentials has %d row(s) not encrypted (%s): "+
			"delete them, or save them again through a dev api that has CREDENTIALS_ENCRYPTION_KEY_BASE64",
			n, security.EncryptedPrefix))
	}
	return nil
}

// refusal says which environment an unsafe setting was found in.
func refusal(c *config.Config, err error) error {
	return fmt.Errorf("unsafe with GEMBO_ENV=%s (%s is for local development only): %w", c.Env, config.EnvDev, err)
}

func checkJWTSecret(secret string) error { return checkSigningSecret("AUTH_JWT_SECRET", secret) }

func checkSigningSecret(name, secret string) error {
	switch {
	case secret == "" || secret == publishedJWTSecret:
		return fmt.Errorf("%s is not set, or has the published value", name)
	case len(secret) < minJWTSecretBytes:
		return fmt.Errorf("%s is shorter than %d bytes", name, minJWTSecretBytes)
	}
	return nil
}

func checkDatabaseURL(url string) error {
	parsed, err := pgconn.ParseConfig(url)
	if err != nil {
		// Not wrapped: the parser quotes the URL, which holds the password.
		return errors.New("DATABASE_URL cannot be parsed")
	}
	if parsed.Password == devDatabasePassword {
		return errors.New("DATABASE_URL has the development password")
	}
	return nil
}

// checkNotificationKey asks for a usable key that is not the one of exchange
// credentials, which a binary that holds both can tell.
func checkNotificationKey(key, credentialKey string) error {
	if key == "" {
		return errors.New("NOTIFICATIONS_ENCRYPTION_KEY_BASE64 is not set")
	}
	if _, err := security.NewCredentialCipherFromBase64(key); err != nil {
		return fmt.Errorf("NOTIFICATIONS_ENCRYPTION_KEY_BASE64: %w", err)
	}
	if strings.TrimSpace(key) == strings.TrimSpace(credentialKey) {
		return errors.New("NOTIFICATIONS_ENCRYPTION_KEY_BASE64 is the key of the exchange credentials: it must be its own")
	}
	return nil
}

// checkTransferPublicKey takes no key at all, with which no transfer key can be
// stored, or one that is usable. A process that seals holds no private key.
func checkTransferPublicKey(public, private string) error {
	if private != "" {
		return errors.New("TRANSFER_KEYS_PRIVATE_KEY_BASE64 is set: only wallet-manager may hold it")
	}
	if public == "" {
		return nil
	}
	if _, err := transferkey.DecodeKey(public); err != nil {
		return fmt.Errorf("TRANSFER_KEYS_PUBLIC_KEY_BASE64: %w", err)
	}
	return nil
}

func checkTransferPrivateKey(private string, sending bool) error {
	if private == "" {
		if sending {
			return errors.New("TRANSFER_KEYS_PRIVATE_KEY_BASE64 is not set, and the transfer guard is not off")
		}
		return nil
	}
	if _, err := transferkey.DecodeKey(private); err != nil {
		return fmt.Errorf("TRANSFER_KEYS_PRIVATE_KEY_BASE64: %w", err)
	}
	return nil
}

func checkCredentialKey(key string) error {
	if key == "" {
		return errors.New("CREDENTIALS_ENCRYPTION_KEY_BASE64 is not set")
	}
	if _, err := security.NewCredentialCipherFromBase64(key); err != nil {
		return fmt.Errorf("CREDENTIALS_ENCRYPTION_KEY_BASE64: %w", err)
	}
	return nil
}
