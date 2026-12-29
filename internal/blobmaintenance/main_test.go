package blobmaintenance

import (
	"os"
	"testing"

	"xprem/internal/database/postgres/pgtest"
)

func TestMain(m *testing.M) {
	os.Exit(pgtest.RunSerialized(m))
}
