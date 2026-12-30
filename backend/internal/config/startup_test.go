package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/security"
)

const (
	testJWTSecret     = "test-jwt-secret-0123456789abcdefghij"
	testCredentialKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	testNotifyKey     = "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA="
)

var allNeeds = Needs{JWTSecret: true, Database: true, CredentialKey: true, NotificationKey: true}

// secured is a configuration that passes every check.
func secured(env Env) Config {
	cfg := defaults()
	cfg.Env = env
	cfg.Auth.JWTSecret = testJWTSecret
	cfg.Security.CredentialsEncryptionKeyBase64 = testCredentialKey
	cfg.Security.NotificationsEncryptionKeyBase64 = testNotifyKey
	cfg.Database.URL = "postgres://gembo:Zq8-private@db.internal:5432/gembo?sslmode=require"
	return cfg
}

func TestCheckStartup(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Config)
		want   []string // settings named; none means it starts
	}{
		{"complete", func(*Config) {}, nil},
		{"no database configured", func(c *Config) { c.Database.URL = "" }, nil},
		{"no JWT secret", func(c *Config) { c.Auth.JWTSecret = "" }, []string{"AUTH_JWT_SECRET"}},
		{"published JWT secret", func(c *Config) { c.Auth.JWTSecret = publishedJWTSecret }, []string{"AUTH_JWT_SECRET"}},
		{"31-byte JWT secret", func(c *Config) { c.Auth.JWTSecret = strings.Repeat("k", 31) }, []string{"AUTH_JWT_SECRET"}},
		{"32-byte JWT secret", func(c *Config) { c.Auth.JWTSecret = strings.Repeat("k", 32) }, nil},
		{
			"no credential key",
			func(c *Config) { c.Security.CredentialsEncryptionKeyBase64 = "" },
			[]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"credential key of the wrong size",
			func(c *Config) { c.Security.CredentialsEncryptionKeyBase64 = "c2hvcnQ=" },
			[]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"credential key not base64",
			func(c *Config) { c.Security.CredentialsEncryptionKeyBase64 = "!!!" },
			[]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"no notifications key",
			func(c *Config) { c.Security.NotificationsEncryptionKeyBase64 = "" },
			[]string{"NOTIFICATIONS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"notifications key of the wrong size",
			func(c *Config) { c.Security.NotificationsEncryptionKeyBase64 = "c2hvcnQ=" },
			[]string{"NOTIFICATIONS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"the notifications key is the credential key",
			func(c *Config) { c.Security.NotificationsEncryptionKeyBase64 = testCredentialKey },
			[]string{"NOTIFICATIONS_ENCRYPTION_KEY_BASE64"},
		},
		{
			"development database password, as a URL",
			func(c *Config) { c.Database.URL = "postgres://gembo:gembo@localhost:5432/gembo?sslmode=disable" },
			[]string{"DATABASE_URL"},
		},
		{
			"development database password, as keywords",
			func(c *Config) { c.Database.URL = "host=localhost user=gembo password=gembo dbname=gembo" },
			[]string{"DATABASE_URL"},
		},
		{"unparseable database URL", func(c *Config) { c.Database.URL = "postgres://%zz" }, []string{"DATABASE_URL"}},
		{
			"every fault is named at once",
			func(c *Config) {
				c.Auth.JWTSecret = ""
				c.Security.CredentialsEncryptionKeyBase64 = ""
				c.Database.URL = "postgres://gembo:gembo@localhost/gembo"
			},
			[]string{"AUTH_JWT_SECRET", "CREDENTIALS_ENCRYPTION_KEY_BASE64", "DATABASE_URL"},
		},
	}
	for _, env := range []Env{EnvCI, EnvProd} {
		for _, tt := range tests {
			t.Run(string(env)+"/"+tt.name, func(t *testing.T) {
				cfg := secured(env)
				tt.change(&cfg)
				err := cfg.CheckStartup(allNeeds)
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
	cfg := defaults()
	cfg.Database.URL = "postgres://gembo:gembo@localhost/gembo"

	if err := cfg.CheckStartup(Needs{}); err != nil {
		t.Errorf("a binary using no secret: %v", err)
	}
	for name, needs := range map[string]Needs{
		"AUTH_JWT_SECRET":                     {JWTSecret: true},
		"DATABASE_URL":                        {Database: true},
		"CREDENTIALS_ENCRYPTION_KEY_BASE64":   {CredentialKey: true},
		"NOTIFICATIONS_ENCRYPTION_KEY_BASE64": {NotificationKey: true},
	} {
		err := cfg.CheckStartup(needs)
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("needs %+v: error = %v, want it to name %s", needs, err, name)
		}
	}
}

func TestCheckStartupDevAcceptsDevelopmentValues(t *testing.T) {
	cfg := defaults()
	cfg.Env = EnvDev
	cfg.Database.URL = "postgres://gembo:gembo@localhost/gembo"
	if err := cfg.CheckStartup(allNeeds); err != nil {
		t.Fatalf("CheckStartup = %v, want nil in dev", err)
	}
}

func TestCheckStartupRejectsUnknownEnvironment(t *testing.T) {
	for _, env := range []Env{"", "staging", "Dev", "dev "} {
		cfg := secured(env)
		err := cfg.CheckStartup(Needs{})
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
		cfg := secured(EnvProd)
		cfg.Auth.JWTSecret = secrets[0]
		cfg.Security.CredentialsEncryptionKeyBase64 = secrets[1]
		cfg.Database.URL = dbURL
		err := cfg.CheckStartup(allNeeds)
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

func TestLoadEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("env: dev\nEnv: dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for set, want := range map[string]Env{"": EnvProd, "dev": EnvDev, "ci": EnvCI, "prod": EnvProd} {
		t.Setenv("GEMBO_ENV", set)
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Env != want {
			t.Errorf("GEMBO_ENV=%q: Env = %q, want %q (the file must not set it)", set, cfg.Env, want)
		}
	}
}

func TestLoadHasNoDefaultJWTSecret(t *testing.T) {
	t.Setenv("AUTH_JWT_SECRET", "")
	for _, env := range []string{"", "dev", "ci", "prod"} {
		t.Setenv("GEMBO_ENV", env)
		cfg, err := Load("")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Auth.JWTSecret != "" {
			t.Errorf("GEMBO_ENV=%q: JWT secret = %q, want none", env, cfg.Auth.JWTSecret)
		}
	}
}

func TestSetEphemeralJWTSecret(t *testing.T) {
	t.Run("dev without one gets its own", func(t *testing.T) {
		first, second := Config{Env: EnvDev}, Config{Env: EnvDev}
		if !first.SetEphemeralJWTSecret() || !second.SetEphemeralJWTSecret() {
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
		cfg := Config{Env: EnvDev, Auth: AuthConfig{JWTSecret: testJWTSecret}}
		if cfg.SetEphemeralJWTSecret() || cfg.Auth.JWTSecret != testJWTSecret {
			t.Errorf("secret = %q, want it unchanged", cfg.Auth.JWTSecret)
		}
	})

	t.Run("only dev gets one", func(t *testing.T) {
		for _, env := range []Env{EnvCI, EnvProd, "", "staging"} {
			cfg := Config{Env: env}
			if cfg.SetEphemeralJWTSecret() || cfg.Auth.JWTSecret != "" {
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
	for _, env := range []Env{EnvCI, EnvProd} {
		cfg := secured(env)
		if err := cfg.CheckStoredCredentials(ctx, fakeCredentials{}); err != nil {
			t.Errorf("%s, all encrypted: %v", env, err)
		}
		err := cfg.CheckStoredCredentials(ctx, fakeCredentials{unencrypted: 2})
		if err == nil || !strings.Contains(err.Error(), security.EncryptedPrefix) || !strings.Contains(err.Error(), "2 row(s)") {
			t.Errorf("%s, 2 not encrypted: error = %v", env, err)
		}
		// Unknown is not safe: a failed query refuses too.
		broken := errors.New("connection reset")
		if err := cfg.CheckStoredCredentials(ctx, fakeCredentials{err: broken}); !errors.Is(err, broken) {
			t.Errorf("%s, failed query: error = %v", env, err)
		}
	}

	dev := secured(EnvDev)
	if err := dev.CheckStoredCredentials(ctx, fakeCredentials{unencrypted: 2}); err != nil {
		t.Errorf("dev: %v", err)
	}
}
