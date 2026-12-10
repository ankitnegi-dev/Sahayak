//go:build integration

package testutil

import (
	"strings"
	"testing"
)

func TestDatabaseName_ExtractsURLName(t *testing.T) {
	name, err := databaseName("postgres://parentbot:parentbot@127.0.0.1:5432/parentbot_test?sslmode=disable")
	if err != nil {
		t.Fatalf("databaseName() error = %v", err)
	}
	if name != "parentbot_test" {
		t.Errorf("name = %q, want parentbot_test", name)
	}
}

func TestDatabaseName_ExtractsKeyValueName(t *testing.T) {
	name, err := databaseName("host=127.0.0.1 user=parentbot dbname=parentbot_test")
	if err != nil {
		t.Fatalf("databaseName() error = %v", err)
	}
	if name != "parentbot_test" {
		t.Errorf("name = %q, want parentbot_test", name)
	}
}

func TestDatabaseName_MissingNameFails(t *testing.T) {
	_, err := databaseName("postgres://parentbot:parentbot@127.0.0.1:5432/")
	if err == nil {
		t.Fatal("databaseName() error = nil, want a missing-name error")
	}
	if !strings.Contains(err.Error(), "no database name") {
		t.Errorf("error %q does not explain the missing name", err)
	}
}
