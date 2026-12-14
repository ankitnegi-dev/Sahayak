//go:build integration

// Package testutil holds integration-test infrastructure shared by the queue,
// worker and end-to-end tests. It is compiled only with the integration tag.
//
// Both helpers fail the test loudly when the dependency is missing or the
// connection string points at a non-test database. They never skip: a skipped
// queue test would report green while the system cannot deliver a message.
package testutil

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Postgres returns a pool for TEST_DATABASE_URL and verifies it is reachable.
//
// The database name must end in "_test", matching ADR-026. The helper uses a
// dedicated URL so a developer's real database can never be truncated.
func Postgres(t *testing.T) *pgxpool.Pool {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://parentbot:parentbot@127.0.0.1:5432/parentbot_test?sslmode=disable"
	}

	name, err := databaseName(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	if !strings.HasSuffix(name, "_test") {
		t.Fatalf("refusing to run integration tests against database %q: name must end in _test (set TEST_DATABASE_URL to a *_test database)", name)
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping test database: %v (is Postgres running?)", err)
	}

	return pool
}

// CleanDB truncates every application table, including audit_log.
//
// Tests run repeatedly against the same database and assert exact audit
// counts, so leaving audit rows behind makes a second run fail. TRUNCATE does
// not fire the append-only row triggers on processed_messages.
func CleanDB(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	ctx := context.Background()
	tables := []string{
		"audit_log", "conversation_turns", "approval_turns", "approval_attempts", "unknown_senders", "voice_attempts", "message_outbox", "worker_jobs", "approvals",
		"booking_requests", "orders", "processed_messages", "conversations", "limits",
		"saved_places", "family_links", "users",
	}
	for _, table := range tables {
		_, err := pool.Exec(ctx, "TRUNCATE TABLE "+table+" CASCADE")
		if err != nil {
			t.Fatalf("truncate %s: %v", table, err)
		}
	}
}

// CreateUser inserts a user and returns its ID.
func CreateUser(t *testing.T, pool *pgxpool.Pool, phone, role string) string {
	t.Helper()

	var id string
	err := pool.QueryRow(context.Background(),
		"INSERT INTO users (phone, role, language) VALUES ($1, $2, 'hi') RETURNING id::text",
		phone, role).Scan(&id)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return id
}

// databaseName extracts the database name from a Postgres connection string.
func databaseName(dsn string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", err
		}
		name := strings.TrimPrefix(u.Path, "/")
		if name == "" {
			return "", fmt.Errorf("no database name in URL path")
		}
		return name, nil
	}

	for _, part := range strings.Fields(dsn) {
		if strings.HasPrefix(part, "dbname=") {
			return strings.TrimPrefix(part, "dbname="), nil
		}
	}
	return "", fmt.Errorf("no dbname found in connection string")
}
