package postgres

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestMigrationsIn_EmbeddedVersionsAreUnique(t *testing.T) {
	list, err := migrationsIn(migrationFiles)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) == 0 {
		t.Fatal("no embedded migrations")
	}
}

func TestMigrationsIn_RefusesARepeatedVersion(t *testing.T) {
	fsys := fstest.MapFS{
		"migrations/0001_a.sql": {Data: []byte("SELECT 1")},
		"migrations/0002_b.sql": {Data: []byte("SELECT 1")},
		"migrations/0002_c.sql": {Data: []byte("SELECT 1")},
	}
	_, err := migrationsIn(fsys)
	if err == nil || !strings.Contains(err.Error(), "0002_c.sql: version 2 repeats 0002_b.sql") {
		t.Fatalf("err = %v, want the repeat named", err)
	}
}
