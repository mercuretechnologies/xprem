package services

import (
	"container/list"
	"context"
	"io"
	"sync"
	"time"
	cache2 "xprem/internal/cache"

	"golang.org/x/sync/singleflight"
)

const patchReadTimeout = time.Minute

// PatchCache keeps the most recently served patches in memory, up to
// maxBytes for all apps together.
//
// Nothing invalidates it: an update UUID always names the same bundle, so any
// patch ever stored for a pair of UUIDs rebuilds the right one, even once its
// branch is deleted or the patch is computed again.
type PatchCache struct {
	patchStore PatchStore
	maxBytes   int64
	reads      singleflight.Group

	mu              sync.Mutex
	usedBytes       int64
	mostRecentFirst *list.List
	elementsByKey   map[string]*list.Element
}

type cachedPatch struct {
	cacheKey string
	body     []byte
}

func patchCacheKey(appId, branch, targetUpdateUUID, sourceUpdateUUID string) string {
	return cache2.Key("patch", appId, branch, targetUpdateUUID, sourceUpdateUUID)
}

func NewPatchCache(patchStore PatchStore, maxBytes int64) *PatchCache {
	return &PatchCache{
		patchStore:      patchStore,
		maxBytes:        maxBytes,
		mostRecentFirst: list.New(),
		elementsByKey:   map[string]*list.Element{},
	}
}

// Get returns nil, nil when the patch does not exist. The returned bytes are
// shared between requests and must not be modified.
func (c *PatchCache) Get(ctx context.Context, appId, branch, targetUpdateUUID, sourceUpdateUUID string) ([]byte, error) {
	cacheKey := patchCacheKey(appId, branch, targetUpdateUUID, sourceUpdateUUID)
	if body := c.lookup(cacheKey); body != nil {
		return body, nil
	}
	body, err, _ := c.reads.Do(cacheKey, func() (any, error) {
		// A read that ended since the lookup above has stored the patch.
		if body := c.lookup(cacheKey); body != nil {
			return body, nil
		}
		// The read outlives the request that started it: others wait for it.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), patchReadTimeout)
		defer cancel()
		body, err := c.readFromStorage(readCtx, appId, branch, targetUpdateUUID, sourceUpdateUUID)
		if err != nil {
			return nil, err
		}
		c.store(cacheKey, body)
		return body, nil
	})
	if err != nil {
		return nil, err
	}
	return body.([]byte), nil
}

func (c *PatchCache) readFromStorage(ctx context.Context, appId, branch, targetUpdateUUID, sourceUpdateUUID string) ([]byte, error) {
	patch, err := c.patchStore.Get(ctx, appId, branch, targetUpdateUUID, sourceUpdateUUID)
	if err != nil || patch == nil {
		return nil, err
	}
	defer patch.Reader.Close()
	return io.ReadAll(patch.Reader)
}

func (c *PatchCache) lookup(cacheKey string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, found := c.elementsByKey[cacheKey]
	if !found {
		return nil
	}
	c.mostRecentFirst.MoveToFront(element)
	return element.Value.(*cachedPatch).body
}

func (c *PatchCache) store(cacheKey string, body []byte) {
	size := int64(len(body))
	if size == 0 || size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.elementsByKey[cacheKey] = c.mostRecentFirst.PushFront(&cachedPatch{cacheKey: cacheKey, body: body})
	c.usedBytes += size
	for c.usedBytes > c.maxBytes {
		leastRecent := c.mostRecentFirst.Remove(c.mostRecentFirst.Back()).(*cachedPatch)
		delete(c.elementsByKey, leastRecent.cacheKey)
		c.usedBytes -= int64(len(leastRecent.body))
	}
}
