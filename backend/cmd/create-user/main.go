// Command create-user creates a new application user in the database.
//
// Usage:
//
//	create-user -email admin@gembo.local -password admin123 [-staff] [-can-move-funds]
//
// -staff makes the user staff, who halt and resume the whole platform and delete
// its market data through the admin API, with gembo-admin (issues #398, #401).
// To change an existing user, set users.is_staff in the database; it is read on
// each request.
// -can-move-funds lets the user move money between their accounts (issue #384),
// kept in users.can_move_funds.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/joho/godotenv"
	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

func main() {
	email := flag.String("email", "", "user email (required)")
	password := flag.String("password", "", "user password (required)")
	staff := flag.Bool("staff", false, "is staff: may use the admin API, to halt and resume the platform among other things")
	canMove := flag.Bool("can-move-funds", false, "may move money between their own accounts")
	flag.Parse()

	if *email == "" || *password == "" {
		fmt.Fprintln(os.Stderr, "usage: create-user -email <email> -password <password> [-staff] [-can-move-funds]")
		os.Exit(1)
	}

	_ = godotenv.Load()

	cfgPath := os.Getenv("CONFIG_PATH")
	if cfgPath == "" {
		cfgPath = "configs/config.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("load config", "error", err)
		os.Exit(1)
	}

	if cfg.Database.URL == "" {
		slog.Error("DATABASE_URL is required")
		os.Exit(1)
	}

	ctx := context.Background()
	ps, err := pgstore.New(ctx, cfg.Database.URL)
	if err != nil {
		slog.Error("postgres connect", "error", err)
		os.Exit(1)
	}
	defer ps.Close()

	if err := ps.RunMigrations(); err != nil {
		slog.Error("postgres migrations", "error", err)
		os.Exit(1)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(*password), bcrypt.DefaultCost)
	if err != nil {
		slog.Error("hash password", "error", err)
		os.Exit(1)
	}

	u := &domain.User{
		Email:        *email,
		PasswordHash: string(hash),
		IsStaff:      *staff,
		CanMoveFunds: *canMove,
	}
	if err := ps.CreateUser(ctx, u); err != nil {
		slog.Error("create user", "error", err)
		os.Exit(1)
	}

	slog.Info("user created", "email", u.Email, "id", u.ID, "staff", u.IsStaff, "can_move_funds", u.CanMoveFunds)
}
