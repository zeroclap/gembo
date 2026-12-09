// Command delete-user deletes an application user from the database, with its
// exchange credentials and positions.
//
// Usage:
//
//	delete-user -email admin@gembo.local        # shows what would go, deletes nothing
//	delete-user -email admin@gembo.local -yes   # deletes it
//
// It refuses while the user has a position that is not closed or failed: those
// orders are, or may be, on a venue, so close them first. What goes with the
// user cannot be brought back: credentials, positions, and their orders, fills,
// P&L and funding rows.
//
// Tokens already issued to the user are not revoked by this command.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/joho/godotenv"

	"github.com/zeroclap/gembo/internal/config"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

func main() {
	email := flag.String("email", "", "email of the user to delete (required)")
	yes := flag.Bool("yes", false, "delete it; without this only say what would be deleted")
	flag.Parse()

	if *email == "" {
		fmt.Fprintln(os.Stderr, "usage: delete-user -email <email> [-yes]")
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

	d, err := ps.DeleteUser(ctx, *email, *yes)
	switch {
	case errors.Is(err, pgstore.ErrUserNotFound):
		slog.Error("no such user", "email", *email)
		os.Exit(1)
	case errors.Is(err, pgstore.ErrUserHasLivePositions):
		slog.Error("user has positions that are not closed: close them first, nothing was deleted",
			"email", d.Email, "live_positions", d.LivePositions)
		os.Exit(1)
	case err != nil:
		slog.Error("delete user", "error", err)
		os.Exit(1)
	}

	if !d.Applied {
		fmt.Printf("Would delete %s (%s) with %d position(s) and %d exchange credential(s). Nothing was deleted: run again with -yes.\n",
			d.Email, d.ID, d.Positions, d.Credentials)
		return
	}
	slog.Info("user deleted", "email", d.Email, "id", d.ID, "positions", d.Positions, "credentials", d.Credentials)
	fmt.Println("Tokens already issued to this user are not revoked by this command.")
}
