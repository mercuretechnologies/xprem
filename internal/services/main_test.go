package services

import (
	"os"
	"testing"
	"xprem/internal/bucket"
)

// The storage is opened once for the whole package: a publish leaves warm-ups
// running, so a test that swapped it would race the previous one's.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "services-bucket-")
	if err != nil {
		panic(err)
	}
	os.Setenv("STORAGE_MODE", "local")
	os.Setenv("LOCAL_BUCKET_BASE_PATH", dir)
	bucket.GetBucket()
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
