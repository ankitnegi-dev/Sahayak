//go:build integration

package testutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

// TestRedisDB is the only Redis database integration tests may touch.
//
// DB 0 is the development database in docker-compose. Flushing it would wipe
// a developer's queued work and inflight jobs, so the helpers refuse it.
const TestRedisDB = 15

// RedisOptions parses TEST_REDIS_URL and refuses any database other than 15.
//
// An unset URL is an error. Guessing a database is how a destructive test
// helper ends up flushing development state after an environment change.
func RedisOptions(raw string) (asynq.RedisClientOpt, error) {
	if strings.TrimSpace(raw) == "" {
		return asynq.RedisClientOpt{}, errors.New(
			"TEST_REDIS_URL is not set: integration tests require an explicit Redis test database, for example redis://127.0.0.1:6379/15 (database 15)")
	}

	opts, err := redis.ParseURL(raw)
	if err != nil {
		return asynq.RedisClientOpt{}, fmt.Errorf("parse TEST_REDIS_URL: %w", err)
	}
	if opts.DB != TestRedisDB {
		return asynq.RedisClientOpt{}, fmt.Errorf(
			"refusing to use Redis database %d from TEST_REDIS_URL: integration tests require database %d (redis://127.0.0.1:6379/15). Refusing to flush a development database",
			opts.DB, TestRedisDB)
	}

	return asynq.RedisClientOpt{
		Addr:     opts.Addr,
		Username: opts.Username,
		Password: opts.Password,
		DB:       opts.DB,
	}, nil
}

// Redis returns a verified, empty Redis database for integration tests.
//
// It pings first and fails loudly when Redis is unreachable. It flushes only
// after RedisOptions has proven the database number is 15.
func Redis(t *testing.T) asynq.RedisClientOpt {
	t.Helper()

	raw := os.Getenv("TEST_REDIS_URL")
	opts, err := RedisOptions(raw)
	if err != nil {
		t.Fatalf("%v", err)
	}

	client := redis.NewClient(&redis.Options{
		Addr:     opts.Addr,
		Username: opts.Username,
		Password: opts.Password,
		DB:       opts.DB,
	})
	t.Cleanup(func() { _ = client.Close() })

	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping test Redis: %v (is Redis running?)", err)
	}

	// Re-check the database immediately before the destructive flush. This is
	// the same guard as RedisOptions, kept separate so a future refactor
	// cannot accidentally flush before validating.
	if client.Options().DB != TestRedisDB {
		t.Fatalf("refusing to flush Redis database %d: integration tests require database %d",
			client.Options().DB, TestRedisDB)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush test Redis database: %v", err)
	}

	return opts
}
