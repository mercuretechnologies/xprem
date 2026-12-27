package secretcache

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSecret = "xprem/private-key"

var (
	errOutage = errors.New("no answer")
	errDenied = errors.New("access denied")
)

// newTestCache reads with one function per read, the last one repeating, and
// counts the reads. A ttl of 0 makes every known value due for a refresh.
func newTestCache(ttl time.Duration, reads ...func() (string, error)) (*Cache, *atomic.Int32) {
	var count atomic.Int32
	cache := New(ttl, func(string) (string, error) {
		n := int(count.Add(1))
		return reads[min(n, len(reads))-1]()
	}, func(err error) bool { return errors.Is(err, errOutage) })
	return cache, &count
}

func answer(value string) func() (string, error) {
	return func() (string, error) { return value, nil }
}

func failure(err error) func() (string, error) {
	return func() (string, error) { return "", err }
}

func assertServes(t *testing.T, cache *Cache, want string) {
	t.Helper()
	value, err := cache.Get(testSecret)
	require.NoError(t, err)
	assert.Equal(t, want, value)
}

func assertEventuallyServes(t *testing.T, cache *Cache, want string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		value, err := cache.Get(testSecret)
		return err == nil && value == want
	}, 5*time.Second, time.Millisecond)
}

func TestGetReadsOnceWithinTheTTL(t *testing.T) {
	cache, reads := newTestCache(time.Hour, answer("key"))

	assertServes(t, cache, "key")
	assertServes(t, cache, "key")
	assert.EqualValues(t, 1, reads.Load())
}

func TestGetDoesNotKeepAFailedFirstRead(t *testing.T) {
	cache, _ := newTestCache(time.Hour, failure(errOutage), answer("key"))

	value, err := cache.Get(testSecret)
	assert.Empty(t, value)
	assert.ErrorIs(t, err, errOutage)

	assertServes(t, cache, "key")
}

func TestGetServesTheLastValueWhileOneRefreshRuns(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	cache, reads := newTestCache(0, answer("old"), func() (string, error) {
		close(started)
		<-release
		return "new", nil
	}, answer("new"))
	assertServes(t, cache, "old")

	// None of these calls waits for the read the first one started.
	for range 5 {
		assertServes(t, cache, "old")
	}
	<-started
	assert.EqualValues(t, 2, reads.Load())

	close(release)
	assertEventuallyServes(t, cache, "new")
}

func TestGetKeepsTheLastValueWhenTheRefreshGetsNoAnswer(t *testing.T) {
	cache, reads := newTestCache(0, answer("old"), failure(errOutage), answer("new"))
	cache.retryPause = time.Hour
	assertServes(t, cache, "old")

	// The pause holds the next refresh back, however many calls come in.
	assert.Never(t, func() bool {
		value, err := cache.Get(testSecret)
		return err != nil || value != "old" || reads.Load() > 2
	}, 200*time.Millisecond, time.Millisecond)
}

func TestGetRefreshesAgainAfterThePause(t *testing.T) {
	cache, _ := newTestCache(0, answer("old"), failure(errOutage), answer("new"))
	cache.retryPause = time.Millisecond
	assertServes(t, cache, "old")

	assertEventuallyServes(t, cache, "new")
}

func TestGetDropsTheLastValueWhenTheSecretIsNotReadable(t *testing.T) {
	cache, _ := newTestCache(0, answer("old"), failure(errDenied))
	assertServes(t, cache, "old")

	// The call that starts the refresh is still served.
	assertServes(t, cache, "old")
	assert.Eventually(t, func() bool {
		value, err := cache.Get(testSecret)
		return value == "" && errors.Is(err, errDenied)
	}, 5*time.Second, time.Millisecond)
}

func TestClearMakesTheNextGetReadAgain(t *testing.T) {
	cache, reads := newTestCache(time.Hour, answer("first"), answer("second"))
	assertServes(t, cache, "first")

	cache.Clear()
	assertServes(t, cache, "second")
	assert.EqualValues(t, 2, reads.Load())
}
