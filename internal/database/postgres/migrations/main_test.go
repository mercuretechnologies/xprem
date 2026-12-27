package migrations_test

import (
	"os"
	"testing"
	"xprem/internal/database/postgres/pgtest"
)

// The tests here roll migrations back and forward on the database every
// Postgres-backed package shares, so they must not overlap with them.
func TestMain(m *testing.M) {
	os.Exit(pgtest.RunSerialized(m))
}
