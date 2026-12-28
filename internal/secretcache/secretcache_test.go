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

func TestGetReadsAgainOnlyAfterThePauseThatFollowsAFailedFirstRead(t *testing.T) {
	cache, reads := newTestCache(time.Hour, failure(errDenied), answer("key"))
	cache.retryPause = 100 * time.Millisecond

	for range 5 {
		value, err := cache.Get(testSecret)
		assert.Empty(t, value)
		assert.ErrorIs(t, err, errDenied)
	}
	assert.EqualValues(t, 1, reads.Load())

	assertEventuallyServes(t, cache, "key")
}

func TestGetReadsAgainAtOnceAfterAReadAsLongAsThePause(t *testing.T) {
	cache, _ := newTestCache(time.Hour, func() (string, error) {
		time.Sleep(20 * time.Millisecond)
		return "", errOutage
	}, answer("key"))
	cache.retryPause = 20 * time.Millisecond

	_, err := cache.Get(testSecret)
	require.ErrorIs(t, err, errOutage)
	assertServes(t, cache, "key")
}

func TestFreshReadsDuringThePauseAndEndsIt(t *testing.T) {
	cache, _ := newTestCache(time.Hour, failure(errDenied), answer("key"))
	_, err := cache.Get(testSecret)
	require.ErrorIs(t, err, errDenied)

	value, err := cache.Fresh(testSecret)
	require.NoError(t, err)
	assert.Equal(t, "key", value)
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

func TestFreshReadsAgainWithinTheTTL(t *testing.T) {
	cache, reads := newTestCache(time.Hour, answer("first"), answer("second"))
	assertServes(t, cache, "first")

	value, err := cache.Fresh(testSecret)
	require.NoError(t, err)
	assert.Equal(t, "second", value)
	assertServes(t, cache, "second")
	assert.EqualValues(t, 2, reads.Load())
}

func TestFreshFailsOnAnOutageAndKeepsTheLastValue(t *testing.T) {
	cache, _ := newTestCache(time.Hour, answer("old"), failure(errOutage))
	cache.retryPause = time.Hour
	assertServes(t, cache, "old")

	_, err := cache.Fresh(testSecret)
	assert.ErrorIs(t, err, errOutage)
	assertServes(t, cache, "old")
}

func TestFreshFailsAndDropsTheLastValueWhenTheSecretIsNotReadable(t *testing.T) {
	cache, _ := newTestCache(time.Hour, answer("old"), failure(errDenied))
	assertServes(t, cache, "old")

	_, err := cache.Fresh(testSecret)
	assert.ErrorIs(t, err, errDenied)
	_, err = cache.Get(testSecret)
	assert.ErrorIs(t, err, errDenied)
}

func TestFreshWaitsForTheReadUnderWayAndMakesItsOwn(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var reading, overlaps atomic.Int32
	slow := func() (string, error) {
		close(started)
		<-release
		return "first", nil
	}
	cache, reads := newTestCache(time.Hour, slow, answer("second"))
	inner := cache.read
	cache.read = func(name string) (string, error) {
		if reading.Add(1) > 1 {
			overlaps.Add(1)
		}
		defer reading.Add(-1)
		return inner(name)
	}

	first := make(chan string, 1)
	go func() {
		value, _ := cache.Get(testSecret)
		first <- value
	}()
	<-started
	fresh := make(chan string, 1)
	go func() {
		value, _ := cache.Fresh(testSecret)
		fresh <- value
	}()
	// Fresh did not join the first read: it is still waiting for its turn.
	select {
	case value := <-fresh:
		t.Errorf("Fresh returned %q before the read under way ended", value)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	assert.Equal(t, "first", <-first)
	assert.Equal(t, "second", <-fresh)
	assert.EqualValues(t, 2, reads.Load())
	assert.Zero(t, overlaps.Load())
}

func TestClearMakesTheNextGetReadAgain(t *testing.T) {
	cache, reads := newTestCache(time.Hour, answer("first"), answer("second"))
	assertServes(t, cache, "first")

	cache.Clear()
	assertServes(t, cache, "second")
	assert.EqualValues(t, 2, reads.Load())
}

func TestGetOfAnUnknownSecretTakesTheValueOfTheReadItWaitedFor(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	slow := func() (string, error) {
		close(started)
		<-release
		return "first", nil
	}
	cache, reads := newTestCache(time.Hour, slow, failure(errOutage))

	fresh := make(chan string, 1)
	go func() {
		value, _ := cache.Fresh(testSecret)
		fresh <- value
	}()
	<-started
	got := make(chan string, 1)
	go func() {
		value, _ := cache.Get(testSecret)
		got <- value
	}()
	// Let Get wait for its turn behind the read under way.
	time.Sleep(50 * time.Millisecond)

	close(release)
	assert.Equal(t, "first", <-fresh)
	assert.Equal(t, "first", <-got)
	assert.EqualValues(t, 1, reads.Load())
}

func TestTheLockOfASecretDoesNotOutliveItsReads(t *testing.T) {
	cache, _ := newTestCache(time.Hour, failure(errDenied))
	for _, name := range []string{"unreadable-1", "unreadable-2"} {
		_, err := cache.Get(name)
		require.ErrorIs(t, err, errDenied)
		_, err = cache.Fresh(name)
		require.ErrorIs(t, err, errDenied)
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	assert.Empty(t, cache.reading)
}
