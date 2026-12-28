package services

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"xprem/internal/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowPatchStore answers after a second with the patch named by its source, or
// with the read's own cancellation.
type slowPatchStore struct {
	fakePatchStore
	patchesBySource map[string][]byte
	readErr         error
	reads           atomic.Int32
}

func (s *slowPatchStore) Get(ctx context.Context, _, _, _, source string) (*types.BucketFile, error) {
	s.reads.Add(1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(time.Second):
	}
	body, found := s.patchesBySource[source]
	if s.readErr != nil || !found {
		return nil, s.readErr
	}
	return &types.BucketFile{Reader: io.NopCloser(bytes.NewReader(body))}, nil
}

func readPatch(t *testing.T, cache *PatchCache, source string) []byte {
	t.Helper()
	body, err := cache.Get(context.Background(), "app", "main", "target", source)
	require.NoError(t, err)
	return body
}

func TestPatchCacheSharesOneReadThatSurvivesADisconnectedClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowPatchStore{patchesBySource: map[string][]byte{"a": []byte("patch")}}
		cache := NewPatchCache(store, 100)
		firstCtx, disconnectFirst := context.WithCancel(context.Background())
		firstErr := make(chan error, 1)
		go func() {
			_, err := cache.Get(firstCtx, "app", "main", "target", "a")
			firstErr <- err
		}()
		synctest.Wait()

		var others sync.WaitGroup
		for range 50 {
			others.Go(func() {
				body, err := cache.Get(context.Background(), "app", "main", "target", "a")
				assert.NoError(t, err)
				assert.Equal(t, []byte("patch"), body)
			})
		}
		synctest.Wait()
		disconnectFirst()
		assert.ErrorIs(t, <-firstErr, context.Canceled)
		others.Wait()

		assert.EqualValues(t, 1, store.reads.Load())
	})
}

func TestPatchCacheDropsTheLeastRecentlyUsedPatchFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowPatchStore{patchesBySource: map[string][]byte{
			"a": []byte("aaaa"), "b": []byte("bbbb"), "c": []byte("cccc"), "tooBig": []byte("more than ten bytes"),
		}}
		cache := NewPatchCache(store, 10)
		readPatch(t, cache, "a")
		readPatch(t, cache, "b")
		readPatch(t, cache, "a")
		readPatch(t, cache, "c")
		assert.Equal(t, []byte("more than ten bytes"), readPatch(t, cache, "tooBig"))
		assert.EqualValues(t, 8, cache.usedBytes)

		readsBefore := store.reads.Load()
		assert.Equal(t, []byte("aaaa"), readPatch(t, cache, "a"))
		assert.Equal(t, []byte("cccc"), readPatch(t, cache, "c"))
		assert.Equal(t, readsBefore, store.reads.Load())
		assert.Equal(t, []byte("bbbb"), readPatch(t, cache, "b"))
		assert.Equal(t, readsBefore+1, store.reads.Load())
	})
}

func TestPatchCacheForgetsErrorsAndMissingPatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowPatchStore{patchesBySource: map[string][]byte{}, readErr: errors.New("bucket down")}
		cache := NewPatchCache(store, 100)
		_, err := cache.Get(context.Background(), "app", "main", "target", "a")
		assert.ErrorIs(t, err, store.readErr)

		store.readErr = nil
		assert.Nil(t, readPatch(t, cache, "a"))

		store.patchesBySource["a"] = []byte("patch")
		assert.Equal(t, []byte("patch"), readPatch(t, cache, "a"))
	})
}
