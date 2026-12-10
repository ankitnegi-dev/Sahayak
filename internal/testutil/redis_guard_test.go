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

func TestRedisOptions_DefaultIsTestDatabase(t *testing.T) {
	opts, err := RedisOptions("")
	if err != nil {
		t.Fatalf("RedisOptions(default) error = %v", err)
	}
	if opts.DB != TestRedisDB {
		t.Errorf("DB = %d, want %d", opts.DB, TestRedisDB)
	}
}
