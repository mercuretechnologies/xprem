package bucket

import (
	"context"
	"errors"
	"strings"
	"testing"
	"xprem/internal/objectstore"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingDeleteStore struct {
	objectstore.Store
	deleted []string
}

func (r *recordingDeleteStore) DeleteMany(_ context.Context, keys []string) map[string]error {
	r.deleted = append(r.deleted, keys...)
	return map[string]error{keys[0]: errors.New("refused")}
}

func TestBlobDeleteManyOnlyEverNamesBlobsOfTheApp(t *testing.T) {
	const appId = "0b6f6d3e-6a51-4c1c-9d0e-3a8f8a0c5b11"
	hash := strings.Repeat("a", 42) + "A"
	otherHash := strings.Repeat("b", 42) + "A"
	store := &recordingDeleteStore{}
	blobs := &BlobStore{objectStore: objectstore.WithPrefix(store, "tenant/")}
	ctx := context.Background()

	refused := map[string]struct {
		appId  string
		hashes []string
	}{
		"no app":                       {"", []string{hash}},
		"parent directory as app":      {"..", []string{hash}},
		"app with a path":              {appId + "/cas", []string{hash}},
		"app that is not a UUID":       {"my-app", []string{hash}},
		"UUID in another spelling":     {strings.ToUpper(appId), []string{hash}},
		"no hash":                      {appId, []string{""}},
		"hash leaving cas":             {appId, []string{"../" + strings.Repeat("a", 39) + "A"}},
		"hash with a suffix":           {appId, []string{hash + ".pending-1"}},
		"one bad hash among good ones": {appId, []string{hash, "..", otherHash}},
	}
	for name, input := range refused {
		_, err := blobs.DeleteMany(ctx, input.appId, input.hashes)
		assert.Error(t, err, name)
	}
	require.Empty(t, store.deleted)

	failures, err := blobs.DeleteMany(ctx, appId, []string{hash, otherHash})
	require.NoError(t, err)
	assert.Equal(t, []string{"tenant/" + appId + "/cas/" + hash, "tenant/" + appId + "/cas/" + otherHash}, store.deleted)
	require.Len(t, failures, 1)
	assert.Error(t, failures[hash])
}
