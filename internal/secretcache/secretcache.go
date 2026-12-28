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

// The pause between two reads of a secret after a failed one.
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

	entries  sync.Map // name -> *entry
	failures sync.Map // name -> failedRead, of the secrets with no known value
	flight   singleflight.Group

	mu      sync.Mutex
	reading map[string]*readLock
}

type entry struct {
	value      string
	refreshAt  time.Time
	refreshing atomic.Bool
}

type failedRead struct {
	err     error
	retryAt time.Time
}

// readLock makes the reads of one secret wait for each other. It lasts as long
// as a read holds or awaits it.
type readLock struct {
	sync.Mutex
	users int
}

// New returns a cache that reads secrets with read. transient tells a manager
// that did not answer from one that answered that the secret is not readable.
func New(ttl time.Duration, read func(name string) (string, error), transient func(error) bool) *Cache {
	return &Cache{ttl: ttl, retryPause: retryPause, read: read, transient: transient, reading: map[string]*readLock{}}
}

// Get returns the value of a secret. It fails only when no value is known:
// that read is made by the caller, and its failure is answered to every caller
// until the pause ends.
func (c *Cache) Get(name string) (string, error) {
	if known, ok := c.entries.Load(name); ok {
		e := known.(*entry)
		if !time.Now().Before(e.refreshAt) && e.refreshing.CompareAndSwap(false, true) {
			go c.refresh(name, e)
		}
		return e.value, nil
	}
	// One read for every caller of an unknown secret; other secrets are not
	// held up.
	value, err, _ := c.flight.Do(name, func() (any, error) {
		defer c.lockReads(name)()
		// The read awaited may have made the secret known.
		if known, ok := c.entries.Load(name); ok {
			return known.(*entry).value, nil
		}
		if last, ok := c.failures.Load(name); ok && time.Now().Before(last.(failedRead).retryAt) {
			return "", last.(failedRead).err
		}
		// Counted from the start of the read: one that timed out has already
		// made its callers wait.
		retryAt := time.Now().Add(c.retryPause)
		value, err := c.settle(name)
		if err != nil {
			c.failures.Store(name, failedRead{err: err, retryAt: retryAt})
		}
		return value, err
	})
	return value.(string), err
}

// Fresh reads a secret from the manager whatever is known of it, for a caller
// that must not act on an old value: it fails when that read fails. The read
// is its own, never one that started before the call.
func (c *Cache) Fresh(name string) (string, error) {
	defer c.lockReads(name)()
	return c.settle(name)
}

// Reread is Fresh for a caller that must leave the known value alone. It only
// ends the pause that follows a failed read.
func (c *Cache) Reread(name string) (string, error) {
	defer c.lockReads(name)()
	value, err := c.read(name)
	if err == nil {
		c.failures.Delete(name)
	}
	return value, err
}

// GetWithoutRecordingFailure is Get for a caller whose failed read must not be
// answered to the others.
func (c *Cache) GetWithoutRecordingFailure(name string) (string, error) {
	if known, ok := c.entries.Load(name); ok {
		return known.(*entry).value, nil
	}
	defer c.lockReads(name)()
	// The read awaited may have made the secret known.
	if known, ok := c.entries.Load(name); ok {
		return known.(*entry).value, nil
	}
	return c.settle(name)
}

// Clear forgets every secret, so that the next Get of each reads it again. A
// read already under way is not cancelled, and still stores its value.
func (c *Cache) Clear() {
	c.entries.Clear()
	c.failures.Clear()
}

// refresh reads again a secret whose value is due, unless another read settled
// it in the meantime.
func (c *Cache) refresh(name string, due *entry) {
	defer c.lockReads(name)()
	if known, _ := c.entries.Load(name); known == any(due) {
		c.settle(name)
	}
}

// lockReads waits for the turn of a read of a secret, and returns what ends
// that turn: the reads of one secret never overlap.
func (c *Cache) lockReads(name string) (unlock func()) {
	c.mu.Lock()
	lock := c.reading[name]
	if lock == nil {
		lock = &readLock{}
		c.reading[name] = lock
	}
	lock.users++
	c.mu.Unlock()

	lock.Lock()
	return func() {
		lock.Unlock()
		c.mu.Lock()
		if lock.users--; lock.users == 0 {
			delete(c.reading, name)
		}
		c.mu.Unlock()
	}
}

// settle makes one read of a secret and records its outcome. Its caller holds
// the lock of the secret's reads.
func (c *Cache) settle(name string) (string, error) {
	known, _ := c.entries.Load(name)
	value, err := c.read(name)
	switch {
	case err == nil:
		c.entries.Store(name, &entry{value: value, refreshAt: time.Now().Add(c.ttl)})
		c.failures.Delete(name)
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
