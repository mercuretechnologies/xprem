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
			go c.refresh(name, e)
		}
		return e.value, nil
	}
	// One read per secret; other secrets are not held up.
	value, err, _ := c.flight.Do(name, func() (any, error) {
		if known, ok := c.entries.Load(name); ok {
			return known.(*entry).value, nil
		}
		value, err := c.read(name)
		if err != nil {
			log.Printf("Failed to read secret %s: %v", name, err)
			return "", err
		}
		c.entries.Store(name, &entry{value: value, refreshAt: time.Now().Add(c.ttl)})
		return value, nil
	})
	return value.(string), err
}

// Clear forgets every secret, so that the next Get of each reads it again. A
// read already under way is not cancelled, and still stores its value.
func (c *Cache) Clear() {
	c.entries.Clear()
}

// refresh reads a known secret again. Each outcome replaces the entry, which
// lets the next refresh start, unless the entry was cleared in the meantime.
func (c *Cache) refresh(name string, stale *entry) {
	value, err := c.read(name)
	switch {
	case err == nil:
		c.entries.CompareAndSwap(name, stale, &entry{value: value, refreshAt: time.Now().Add(c.ttl)})
	case c.transient(err):
		// No answer says nothing about the secret: the value stays, and the
		// manager gets a pause before the next attempt.
		log.Printf("Failed to refresh secret %s, its last value stays in use: %v", name, err)
		c.entries.CompareAndSwap(name, stale, &entry{value: stale.value, refreshAt: time.Now().Add(c.retryPause)})
	default:
		// The manager answered, or the failure is not a known outage: a
		// secret that may have been revoked is not served any longer.
		log.Printf("Failed to refresh secret %s, its last value is dropped: %v", name, err)
		c.entries.CompareAndDelete(name, stale)
	}
}
