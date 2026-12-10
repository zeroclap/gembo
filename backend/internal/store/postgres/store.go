// Package postgres implements store.PositionStore backed by PostgreSQL.
package postgres

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"

	"github.com/golang-migrate/migrate/v4"
	pgmigrate "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/zeroclap/gembo/internal/pkg/security"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store implements store.PositionStore using PostgreSQL via pgx.
type Store struct {
	pool             *pgxpool.Pool
	credentialCipher *security.CredentialCipher
}

// New creates a new PostgreSQL store and connects to the database.
func New(ctx context.Context, connStr string) (*Store, error) {
	pool, err := pgxpool.New(ctx, connStr)
	if err != nil {
		return nil, fmt.Errorf("postgres connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres ping: %w", err)
	}
	return &Store{pool: pool}, nil
}

// WithCredentialCipher configures encryption for sensitive credential fields.
func (s *Store) WithCredentialCipher(c *security.CredentialCipher) *Store {
	s.credentialCipher = c
	return s
}

// Close closes the connection pool.
func (s *Store) Close() {
	s.pool.Close()
}

// RunMigrations applies all pending database migrations.
//
// A database at a version this build has no migration for was migrated by a
// newer release. It is left as it is, also when that release's migration
// failed: this build has nothing to apply, and a release has to be able to be
// rolled back (issue #76). So a migration must keep the release before it
// working.
func (s *Store) RunMigrations() error {
	return s.runMigrations(migrationsFS, "migrations")
}

func (s *Store) runMigrations(files fs.FS, dir string) error {
	srcDriver, err := iofs.New(files, dir)
	if err != nil {
		return fmt.Errorf("migrations source: %w", err)
	}

	// Use stdlib adapter from pgx to get a *sql.DB for the migrate driver.
	db := stdlib.OpenDBFromPool(s.pool)
	defer db.Close()

	dbDriver, err := pgmigrate.WithInstance(db, &pgmigrate.Config{})
	if err != nil {
		return fmt.Errorf("migrations db driver: %w", err)
	}
	// The driver holds a connection of its own until it is closed, and Close
	// on the store would wait for it forever.
	defer func() { _ = dbDriver.Close() }()

	m, err := migrate.NewWithInstance("iofs", srcDriver, "postgres", dbDriver)
	if err != nil {
		return fmt.Errorf("migrations init: %w", err)
	}

	current, dirty, err := m.Version()
	switch {
	case errors.Is(err, migrate.ErrNilVersion): // nothing applied yet
	case err != nil:
		return fmt.Errorf("migrations version: %w", err)
	default:
		latest, err := latestVersion(srcDriver)
		if err != nil {
			return err
		}
		if current > latest {
			slog.Warn("database schema is from a newer release: not migrating",
				"database_version", current, "build_version", latest, "dirty", dirty)
			return nil
		}
	}

	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("migrations up: %w", err)
	}

	return nil
}

// latestVersion is the highest version src has a migration for.
func latestVersion(src source.Driver) (uint, error) {
	v, err := src.First()
	if err != nil {
		return 0, fmt.Errorf("migrations first version: %w", err)
	}
	for {
		next, err := src.Next(v)
		if errors.Is(err, os.ErrNotExist) {
			return v, nil
		}
		if err != nil {
			return 0, fmt.Errorf("migrations version after %d: %w", v, err)
		}
		v = next
	}
}
