// Command seed creates the local demo family and its saved places.
//
// It is idempotent and safe to run before every demo. The numbers must be
// E.164, exactly as they appear in the users table. Nothing is deleted.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/ankitnegi-dev/Sahayak/internal/seed"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	opts, err := seed.Load(os.Getenv)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}

	result, err := seed.Run(ctx, store.NewStore(pool), opts)
	if err != nil {
		return err
	}
	slog.Info("seeded family", "parent_id", result.ParentID, "child_id", result.ChildID)
	return nil
}
