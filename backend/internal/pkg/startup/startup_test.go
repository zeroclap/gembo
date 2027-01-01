package startup

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/pkg/security"
)

const (
	testJWTSecret     = "test-jwt-secret-0123456789abcdefghij"
	testCredentialKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	testNotifyKey     = "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA="
)

var allNeeds = Needs{JWTSecret: true, Database: true, CredentialKey: true, NotificationKey: true}

// secured is a configuration that passes every check.
func secured(env config.Env) config.Config {
	cfg := config.Config{Env: env}
	cfg.Auth.JWTSecret = testJWTSecret
	cfg.Security.CredentialsEncryptionKeyBase64 = testCredentialKey
	cfg.Security.NotificationsEncryptionKeyBase64 = testNotifyKey
	cfg.Database.URL = "postgres://gembo:Zq8-private@db.internal:5432/gembo?sslmode=require"
	return cfg
}

func TestCheckStartup(t *testing.T) {
	tests := []struct {
		name   string
		change func(*config.Config)
		want   []string // settings named; none means it starts
	}{
		{"complete", func(*config.Config) {}, nil},
		{"no database configured", func(c *config.Config) { c.Database.URL = "" }, nil},
		{"no JWT secret", func(c *config.Config) { c.Auth.JWTSecret = "" }, []string{"AUTH_JWT_SECRET"}},
		{"published JWT secret", func(c *config.Config) { c.Auth.JWTSecret = publishedJWTSecret }, []string{"AUTH_JWT_SECRET"}},
		{"31-byte JWT secret", func(c *config.Config) { c.Auth.JWTSecret = strings.Repeat("k", 31) }, []string{"AUTH_JWT_SECRET"}},
		{"32-byte JWT secret", func(c *config.Config) { c.Auth.JWTSecret = strings.Repeat("k", 32) }, nil},
		{
			"no credential key",
			func(c *config.Config) { c.Security.CredentialsEncryptionKeyBase64 = "" },
			[]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"credential key of the wrong size",
			func(c *config.Config) { c.Security.CredentialsEncryptionKeyBase64 = "c2hvcnQ=" },
			[]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"credential key not base64",
			func(c *config.Config) { c.Security.CredentialsEncryptionKeyBase64 = "!!!" },
			[]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"no notifications key",
			func(c *config.Config) { c.Security.NotificationsEncryptionKeyBase64 = "" },
			[]string{"NOTIFICATIONS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"notifications key of the wrong size",
			func(c *config.Config) { c.Security.NotificationsEncryptionKeyBase64 = "c2hvcnQ=" },
			[]string{"NOTIFICATIONS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"the notifications key is the credential key",
			func(c *config.Config) { c.Security.NotificationsEncryptionKeyBase64 = testCredentialKey },
			[]string{"NOTIFICATIONS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"development database password, as a URL",
			func(c *config.Config) { c.Database.URL = "postgres://gembo:gembo@localhost:5432/gembo?sslmode=disable" },
			[]string{"DATABASE_URL"},
		},
		{
			"development database password, as keywords",
			func(c *config.Config) { c.Database.URL = "host=localhost user=gembo password=gembo dbname=gembo" },
			[]string{"DATABASE_URL"},
		},
		{"unparseable database URL", func(c *config.Config) { c.Database.URL = "postgres://%zz" }, []string{"DATABASE_URL"}},
		{
			"every fault is named at once",
			func(c *config.Config) {
				c.Auth.JWTSecret = ""
				c.Security.CredentialsEncryptionKeyBase64 = ""
				c.Database.URL = "postgres://gembo:gembo@localhost/gembo"
			},
			[]string{"AUTH_JWT_SECRET", "CREDENTIALS_ENCRYPTION_KEY_BASE64", "DATABASE_URL"},
		},
	}
	for _, env := range []config.Env{config.EnvCI, config.EnvProd} {
		for _, tt := range tests {
			t.Run(string(env)+"/"+tt.name, func(t *testing.T) {
				cfg := secured(env)
				tt.change(&cfg)
				err := Check(&cfg, allNeeds)
				if len(tt.want) == 0 {
					if err != nil {
						t.Fatalf("CheckStartup = %v, want nil", err)
					}
					return
				}
				if err == nil {
					t.Fatalf("CheckStartup = nil, want it to name %v", tt.want)
				}
				for _, setting := range tt.want {
					if !strings.Contains(err.Error(), setting) {
						t.Errorf("error %q does not name %s", err, setting)
					}
				}
			})
		}
	}
}

func TestCheckStartupHoldsABinaryOnlyToWhatItUses(t *testing.T) {
	// No secret is configured, and the database password is the published one.
	cfg := config.Config{Env: config.EnvProd}
	cfg.Database.URL = "postgres://gembo:gembo@localhost/gembo"

	if err := Check(&cfg, Needs{}); err != nil {
		t.Errorf("a binary using no secret: %v", err)
	}
	for name, needs := range map[string]Needs{
		"AUTH_JWT_SECRET":                     {JWTSecret: true},
		"DATABASE_URL":                        {Database: true},
		"CREDENTIALS_ENCRYPTION_KEY_BASE64":   {CredentialKey: true},
		"NOTIFICATIONS_ENCRYPTION_KEY_BASE64": {NotificationKey: true},
	} {
		err := Check(&cfg, needs)
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("needs %+v: error = %v, want it to name %s", needs, err, name)
		}
	}
}

func TestCheckStartupDevAcceptsDevelopmentValues(t *testing.T) {
	cfg := config.Config{Env: config.EnvDev}
	cfg.Database.URL = "postgres://gembo:gembo@localhost/gembo"
	if err := Check(&cfg, allNeeds); err != nil {
		t.Fatalf("CheckStartup = %v, want nil in dev", err)
	}
}

func TestCheckStartupRejectsUnknownEnvironment(t *testing.T) {
	for _, env := range []config.Env{"", "staging", "Dev", "dev "} {
		cfg := secured(env)
		err := Check(&cfg, Needs{})
		if err == nil || !strings.Contains(err.Error(), "GEMBO_ENV") {
			t.Errorf("GEMBO_ENV=%q: error = %v, want it to name GEMBO_ENV", env, err)
		}
	}
}

func TestCheckStartupErrorsQuoteNoSecret(t *testing.T) {
	secrets := []string{"short-jwt-secret", "bm90LTMyLWJ5dGVz", "Zq8-private"}
	for _, dbURL := range []string{
		"postgres://gembo:Zq8-private@%zz/gembo",
		"postgres://gembo:Zq8-private@localhost:notaport/gembo",
	} {
		cfg := secured(config.EnvProd)
		cfg.Auth.JWTSecret = secrets[0]
		cfg.Security.CredentialsEncryptionKeyBase64 = secrets[1]
		cfg.Database.URL = dbURL
		err := Check(&cfg, allNeeds)
		if err == nil {
			t.Fatal("want an error")
		}
		for _, s := range secrets {
			if strings.Contains(err.Error(), s) {
				t.Errorf("error quotes %q: %v", s, err)
			}
		}
	}
}

func TestSetEphemeralJWTSecret(t *testing.T) {
	t.Run("dev without one gets its own", func(t *testing.T) {
		first, second := config.Config{Env: config.EnvDev}, config.Config{Env: config.EnvDev}
		if !SetEphemeralJWTSecret(&first) || !SetEphemeralJWTSecret(&second) {
			t.Fatal("SetEphemeralJWTSecret = false, want true")
		}
		if n := len(first.Auth.JWTSecret); n < minJWTSecretBytes {
			t.Errorf("secret is %d bytes, want at least %d", n, minJWTSecretBytes)
		}
		if first.Auth.JWTSecret == second.Auth.JWTSecret {
			t.Error("two runs got the same secret")
		}
	})

	t.Run("a configured one is kept", func(t *testing.T) {
		cfg := config.Config{Env: config.EnvDev, Auth: config.AuthConfig{JWTSecret: testJWTSecret}}
		if SetEphemeralJWTSecret(&cfg) || cfg.Auth.JWTSecret != testJWTSecret {
			t.Errorf("secret = %q, want it unchanged", cfg.Auth.JWTSecret)
		}
	})

	t.Run("only dev gets one", func(t *testing.T) {
		for _, env := range []config.Env{config.EnvCI, config.EnvProd, "", "staging"} {
			cfg := config.Config{Env: env}
			if SetEphemeralJWTSecret(&cfg) || cfg.Auth.JWTSecret != "" {
				t.Errorf("GEMBO_ENV=%q got a secret", env)
			}
		}
	})
}

type fakeCredentials struct {
	unencrypted int
	err         error
}

func (f fakeCredentials) CountUnencryptedExchangeCredentials(context.Context) (int, error) {
	return f.unencrypted, f.err
}

func TestCheckStoredCredentials(t *testing.T) {
	ctx := context.Background()
	for _, env := range []config.Env{config.EnvCI, config.EnvProd} {
		cfg := secured(env)
		if err := CheckStoredCredentials(ctx, &cfg, fakeCredentials{}); err != nil {
			t.Errorf("%s, all encrypted: %v", env, err)
		}
		err := CheckStoredCredentials(ctx, &cfg, fakeCredentials{unencrypted: 2})
		if err == nil || !strings.Contains(err.Error(), security.EncryptedPrefix) || !strings.Contains(err.Error(), "2 row(s)") {
			t.Errorf("%s, 2 not encrypted: error = %v", env, err)
		}
		// Unknown is not safe: a failed query refuses too.
		broken := errors.New("connection reset")
		if err := CheckStoredCredentials(ctx, &cfg, fakeCredentials{err: broken}); !errors.Is(err, broken) {
			t.Errorf("%s, failed query: error = %v", env, err)
		}
	}

	dev := secured(config.EnvDev)
	if err := CheckStoredCredentials(ctx, &dev, fakeCredentials{unencrypted: 2}); err != nil {
		t.Errorf("dev: %v", err)
	}
}
