//go:build integration

package testutil

import (
	"strings"
	"testing"
)

// The destructive test helper must refuse the development database. Running
// the integration suite with TEST_REDIS_URL=redis://127.0.0.1:6379/0 must
// fail before any flush, not silently wipe queued work.
func TestRedisOptions_RejectsDevelopmentDatabase(t *testing.T) {
	_, err := RedisOptions("redis://127.0.0.1:6379/0")
	if err == nil {
		t.Fatal("RedisOptions accepted database 0, want refusal")
	}
	if !strings.Contains(err.Error(), "database 15") {
		t.Errorf("error %q does not explain the required database number", err)
	}
}

func TestRedisOptions_AcceptsTestDatabase(t *testing.T) {
	opts, err := RedisOptions("redis://127.0.0.1:6379/15")
	if err != nil {
		t.Fatalf("RedisOptions(DB 15) error = %v", err)
	}
	if opts.DB != TestRedisDB {
		t.Errorf("DB = %d, want %d", opts.DB, TestRedisDB)
	}
}

// An unset TEST_REDIS_URL must fail, not fall back to a guessed database.
// A silent default is how a developer ends up flushing real queued work.
func TestRedisOptions_RejectsUnsetURL(t *testing.T) {
	_, err := RedisOptions("")
	if err == nil {
		t.Fatal("RedisOptions(\"\") accepted an unset URL, want refusal")
	}
	if !strings.Contains(err.Error(), "TEST_REDIS_URL") {
		t.Errorf("error %q does not name TEST_REDIS_URL", err)
	}
	if !strings.Contains(err.Error(), "database 15") {
		t.Errorf("error %q does not explain the required database number", err)
	}
}
