package services

import (
	"container/list"
	"context"
	"fmt"
	"io"
	"sync"
	"time"
	"xprem/internal/bucket"

	"golang.org/x/sync/singleflight"
)

const patchReadTimeout = time.Minute

// patchCache keeps the most recently served patches in memory, up to
// maxBytes for all apps together.
//
// Nothing invalidates it: an update UUID always names the same bundle, so any
// patch ever stored for a pair of UUIDs rebuilds the right one, even once its
// branch is deleted or the patch is computed again.
type patchCache struct {
	patchStore PatchStore
	maxBytes   int64
	reads      singleflight.Group

	mu               sync.Mutex
	usedBytes        int64
	mostRecentFirst  *list.List
	elementsByObject map[string]*list.Element
}

type cachedPatch struct {
	objectKey string
	body      []byte
}

func newPatchCache(patchStore PatchStore, maxBytes int64) *patchCache {
	return &patchCache{
		patchStore:       patchStore,
		maxBytes:         maxBytes,
		mostRecentFirst:  list.New(),
		elementsByObject: map[string]*list.Element{},
	}
}

// Get returns nil, nil when the patch does not exist. The returned bytes are
// shared between requests and must not be modified.
func (c *patchCache) Get(ctx context.Context, appId, branch, targetUpdateUUID, sourceUpdateUUID string) ([]byte, error) {
	objectKey := bucket.BSDiffObjectKey(appId, branch, targetUpdateUUID, sourceUpdateUUID)
	if body := c.lookup(objectKey); body != nil {
		return body, nil
	}
	sharedRead := c.reads.DoChan(objectKey, func() (any, error) {
		// A read that ended since the lookup above has stored the patch.
		if body := c.lookup(objectKey); body != nil {
			return body, nil
		}
		// The read outlives the request that started it: others wait for it.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), patchReadTimeout)
		defer cancel()
		body, err := c.readFromStorage(readCtx, appId, branch, targetUpdateUUID, sourceUpdateUUID)
		if err != nil {
			return nil, err
		}
		c.store(objectKey, body)
		return body, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-sharedRead:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.([]byte), nil
	}
}

func (c *patchCache) readFromStorage(ctx context.Context, appId, branch, targetUpdateUUID, sourceUpdateUUID string) (body []byte, err error) {
	// The read runs outside the request's goroutine, where a panic would stop
	// the whole server.
	defer func() {
		if recovered := recover(); recovered != nil {
			body, err = nil, fmt.Errorf("panic while reading the patch: %v", recovered)
		}
	}()
	patch, err := c.patchStore.Get(ctx, appId, branch, targetUpdateUUID, sourceUpdateUUID)
	if err != nil || patch == nil {
		return nil, err
	}
	defer patch.Reader.Close()
	return io.ReadAll(patch.Reader)
}

func (c *patchCache) lookup(objectKey string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, found := c.elementsByObject[objectKey]
	if !found {
		return nil
	}
	c.mostRecentFirst.MoveToFront(element)
	return element.Value.(*cachedPatch).body
}

func (c *patchCache) store(objectKey string, body []byte) {
	size := int64(len(body))
	if size == 0 || size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.elementsByObject[objectKey] = c.mostRecentFirst.PushFront(&cachedPatch{objectKey: objectKey, body: body})
	c.usedBytes += size
	for c.usedBytes > c.maxBytes {
		leastRecent := c.mostRecentFirst.Remove(c.mostRecentFirst.Back()).(*cachedPatch)
		delete(c.elementsByObject, leastRecent.objectKey)
		c.usedBytes -= int64(len(leastRecent.body))
	}
}
