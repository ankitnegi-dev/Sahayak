//go:build integration

package limits

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := "postgres://parentbot:parentbot@localhost:5432/parentbot_test?sslmode=disable"
	if v := os.Getenv("TEST_DATABASE_URL"); v != "" {
		dsn = v
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	require.NoError(t, err, "connect to test database")
	t.Cleanup(func() { pool.Close() })
	require.NoError(t, pool.Ping(context.Background()), "ping test database")
	return pool
}

func cleanDB(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	tables := []string{
		"audit_log", "approvals", "orders", "processed_messages",
		"conversations", "limits", "saved_places", "family_links", "users",
	}
	for _, table := range tables {
		_, err := pool.Exec(ctx, "TRUNCATE TABLE "+table+" CASCADE")
		require.NoError(t, err)
	}
}

func createUser(t *testing.T, pool *pgxpool.Pool, phone, role string) string {
	t.Helper()
	var userID string
	err := pool.QueryRow(context.Background(),
		"INSERT INTO users (phone, role, language) VALUES ($1, $2, 'hi') RETURNING id::text",
		phone, role).Scan(&userID)
	require.NoError(t, err)
	return userID
}

func createParent(t *testing.T, pool *pgxpool.Pool, phone string, places map[string]string) string {
	t.Helper()
	parentID := createUser(t, pool, phone, "parent")
	for label, address := range places {
		_, err := pool.Exec(context.Background(),
			"INSERT INTO saved_places (user_id, label, address) VALUES ($1, $2, $3)",
			parentID, label, address)
		require.NoError(t, err)
	}
	return parentID
}

func createChildLink(t *testing.T, pool *pgxpool.Pool, parentID, phone string) string {
	t.Helper()
	childID := createUser(t, pool, phone, "child")
	_, err := pool.Exec(context.Background(),
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)
	return childID
}

func testEngine(t *testing.T, pool *pgxpool.Pool, clock safety.Clock) *conversation.Engine {
	t.Helper()
	s := store.NewStore(pool)
	checker := safety.NewChecker(s, clock, safety.DefaultConfig())
	return conversation.NewEngine(s, llm.FakeExtractor{}, &conversation.FakeBooker{}, checker, &conversation.FakeNotifier{}, clock)
}

type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time { return c.now }
