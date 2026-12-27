// Package secretcache memoizes the secrets read from a secret manager. It is
// process-local: secret values must never reach the shared cache.
package secretcache

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
)

// The pause between two refreshes of a secret after a failed one.
const retryPause = 10 * time.Second

// Cache keeps the last value read of each secret.
//
// A value is served without a read for ttl. After that it is still served at
// once, and one background read refreshes it: a slow or failing manager
// neither delays nor fails the callers of a secret that was read before.
type Cache struct {
	ttl        time.Duration
	retryPause time.Duration
	read       func(name string) (string, error)
	transient  func(error) bool

	entries sync.Map // name -> *entry
	reading sync.Map // name -> *sync.Mutex
	flight  singleflight.Group
}

type entry struct {
	value      string
	refreshAt  time.Time
	refreshing atomic.Bool
}

// New returns a cache that reads secrets with read. transient tells a manager
// that did not answer from one that answered that the secret is not readable.
func New(ttl time.Duration, read func(name string) (string, error), transient func(error) bool) *Cache {
	return &Cache{ttl: ttl, retryPause: retryPause, read: read, transient: transient}
}

// Get returns the value of a secret. It fails only when no value is known:
// that read is made by the caller, and is not memoized when it fails.
func (c *Cache) Get(name string) (string, error) {
	if known, ok := c.entries.Load(name); ok {
		e := known.(*entry)
		if !time.Now().Before(e.refreshAt) && e.refreshing.CompareAndSwap(false, true) {
			go c.fetch(name, e)
		}
		return e.value, nil
	}
	// One read for every caller of an unknown secret; other secrets are not
	// held up.
	value, err, _ := c.flight.Do(name, func() (any, error) {
		if known, ok := c.entries.Load(name); ok {
			return known.(*entry).value, nil
		}
		return c.fetch(name, nil)
	})
	return value.(string), err
}

// Fresh reads a secret from the manager whatever is known of it, for a caller
// that must not act on an old value: it fails when that read fails. The read
// is its own, never one that started before the call.
func (c *Cache) Fresh(name string) (string, error) {
	return c.fetch(name, nil)
}

// Clear forgets every secret, so that the next Get of each reads it again. A
// read already under way is not cancelled, and still stores its value.
func (c *Cache) Clear() {
	c.entries.Clear()
}

// fetch makes one read of a secret and settles its outcome. The reads of one
// secret never overlap. A background refresh passes the entry it refreshes,
// and gives up when another read settled the secret while it waited.
func (c *Cache) fetch(name string, stale *entry) (string, error) {
	lock, _ := c.reading.LoadOrStore(name, new(sync.Mutex))
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	known, _ := c.entries.Load(name)
	if stale != nil && known != any(stale) {
		return "", nil
	}
	value, err := c.read(name)
	switch {
	case err == nil:
		c.entries.Store(name, &entry{value: value, refreshAt: time.Now().Add(c.ttl)})
	case known == nil:
		log.Printf("Failed to read secret %s: %v", name, err)
	case c.transient(err):
		// No answer says nothing about the secret: the value stays, and the
		// manager gets a pause before the next refresh.
		log.Printf("Failed to read secret %s, its last value stays in use: %v", name, err)
		c.entries.Store(name, &entry{value: known.(*entry).value, refreshAt: time.Now().Add(c.retryPause)})
	default:
		// The manager answered, or the failure is not a known outage: a
		// secret that may have been revoked is not served any longer.
		log.Printf("Failed to read secret %s, its last value is dropped: %v", name, err)
		c.entries.Delete(name)
	}
	return value, err
}
