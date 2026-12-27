package gcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"xprem/internal/secretcache"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	secretmanager "google.golang.org/api/secretmanager/v1"
)

const testVersionName = "projects/p/secrets/xprem-private/versions/3"

func newFakeSecretManager(t *testing.T, handler http.HandlerFunc) *secretmanager.Service {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	service, err := secretmanager.NewService(context.Background(),
		option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	return service
}

func TestAccessSecretVersionDecodesPayload(t *testing.T) {
	const pem = "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\n"
	service := newFakeSecretManager(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/"+testVersionName+":access", r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":    testVersionName,
			"payload": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte(pem))},
		})
	})

	value, err := accessSecretVersion(context.Background(), service, testVersionName)
	require.NoError(t, err)
	assert.Equal(t, pem, value)
}

func TestAccessSecretVersionFailsWithoutPayload(t *testing.T) {
	service := newFakeSecretManager(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"name": testVersionName})
	})

	_, err := accessSecretVersion(context.Background(), service, testVersionName)
	assert.ErrorContains(t, err, "has no payload")
}

func TestAccessSecretVersionReturnsAPIErrors(t *testing.T) {
	service := newFakeSecretManager(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Permission denied"}}`))
	})

	_, err := accessSecretVersion(context.Background(), service, testVersionName)
	assert.ErrorContains(t, err, "Permission denied")
}

func useFakeSecretManager(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	initSecretManager.Do(func() {})
	secretManagerService, secretManagerErr = newFakeSecretManager(t, handler), nil
	secretCache.Clear()
}

func writeSecretPayload(w http.ResponseWriter, value string) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"payload": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte(value))},
	})
}

func TestFetchSecretDoesNotWaitForAnotherVersion(t *testing.T) {
	const slowVersion = "projects/p/secrets/slow/versions/1"
	const fastVersion = "projects/p/secrets/fast/versions/1"
	started := make(chan struct{})
	release := make(chan struct{})
	useFakeSecretManager(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/secrets/slow/") {
			close(started)
			<-release
		}
		writeSecretPayload(w, "key")
	})

	slowDone := make(chan string, 1)
	go func() { slowDone <- FetchSecret(slowVersion) }()
	<-started

	fastDone := make(chan string, 1)
	go func() { fastDone <- FetchSecret(fastVersion) }()
	select {
	case value := <-fastDone:
		assert.Equal(t, "key", value)
	case <-time.After(5 * time.Second):
		t.Error("a read of another version waited for the slow one")
	}

	close(release)
	assert.Equal(t, "key", <-slowDone)
}

func TestFetchSecretSharesOneReadPerVersion(t *testing.T) {
	var reads atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	useFakeSecretManager(t, func(w http.ResponseWriter, _ *http.Request) {
		if reads.Add(1) == 1 {
			close(started)
		}
		<-release
		writeSecretPayload(w, "key")
	})

	var wg sync.WaitGroup
	values := make([]string, 5)
	for i := range values {
		wg.Add(1)
		go func() {
			defer wg.Done()
			values[i] = FetchSecret(testVersionName)
		}()
	}
	<-started
	close(release)
	wg.Wait()

	assert.EqualValues(t, 1, reads.Load())
	for _, value := range values {
		assert.Equal(t, "key", value)
	}
}

// expireSecretsAtOnce makes every known secret due for a refresh. The channel
// gets one value per finished read: a test receives the ones of the refreshes
// it started, so that none outlives it.
func expireSecretsAtOnce(t *testing.T) <-chan struct{} {
	t.Helper()
	reads := make(chan struct{}, 10)
	previous := secretCache
	secretCache = secretcache.New(0, func(versionName string) (string, error) {
		defer func() { reads <- struct{}{} }()
		return readSecret(versionName)
	}, secretReadIsTransient)
	t.Cleanup(func() { secretCache = previous })
	return reads
}

func writeSecretManagerError(w http.ResponseWriter, status int) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status}})
}

func TestFetchSecretServesTheLastValueWhenTheReadFails(t *testing.T) {
	var failing atomic.Bool
	useFakeSecretManager(t, func(w http.ResponseWriter, _ *http.Request) {
		if failing.Load() {
			writeSecretManagerError(w, http.StatusServiceUnavailable)
			return
		}
		writeSecretPayload(w, "old")
	})
	reads := expireSecretsAtOnce(t)
	assert.Equal(t, "old", FetchSecret(testVersionName))
	<-reads

	failing.Store(true)
	assert.Equal(t, "old", FetchSecret(testVersionName))
	<-reads
	// Long enough for the outcome of that refresh to be in place.
	for end := time.Now().Add(200 * time.Millisecond); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		assert.Equal(t, "old", FetchSecret(testVersionName))
	}
}

func TestFetchSecretDropsTheLastValueWhenAccessIsDenied(t *testing.T) {
	var denied atomic.Bool
	useFakeSecretManager(t, func(w http.ResponseWriter, _ *http.Request) {
		if denied.Load() {
			writeSecretManagerError(w, http.StatusForbidden)
			return
		}
		writeSecretPayload(w, "old")
	})
	reads := expireSecretsAtOnce(t)
	assert.Equal(t, "old", FetchSecret(testVersionName))
	<-reads

	// The call that starts the refresh is still served.
	denied.Store(true)
	assert.Equal(t, "old", FetchSecret(testVersionName))
	<-reads
	assert.Eventually(t, func() bool { return FetchSecret(testVersionName) == "" }, 5*time.Second, time.Millisecond)
}

func TestSecretReadIsTransientOnlyForAnOutage(t *testing.T) {
	answers := map[string]struct {
		handler   http.HandlerFunc
		transient bool
	}{
		"server error": {func(w http.ResponseWriter, _ *http.Request) {
			writeSecretManagerError(w, http.StatusServiceUnavailable)
		}, true},
		"throttling": {func(w http.ResponseWriter, _ *http.Request) {
			writeSecretManagerError(w, http.StatusTooManyRequests)
		}, true},
		"connection closed": {func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if assert.NoError(t, err) {
				_ = conn.Close()
			}
		}, true},
		"access denied": {func(w http.ResponseWriter, _ *http.Request) {
			writeSecretManagerError(w, http.StatusForbidden)
		}, false},
		"version deleted": {func(w http.ResponseWriter, _ *http.Request) {
			writeSecretManagerError(w, http.StatusNotFound)
		}, false},
		"no payload": {func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"name": testVersionName})
		}, false},
		"empty answer": {func(http.ResponseWriter, *http.Request) {}, false},
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			service := newFakeSecretManager(t, answer.handler)

			_, err := accessSecretVersion(context.Background(), service, testVersionName)
			assert.Error(t, err)
			assert.Equal(t, answer.transient, secretReadIsTransient(err), "%v", err)
		})
	}

	t.Run("no answer in time", func(t *testing.T) {
		release := make(chan struct{})
		service := newFakeSecretManager(t, func(http.ResponseWriter, *http.Request) { <-release })
		defer close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		_, err := accessSecretVersion(ctx, service, testVersionName)
		assert.True(t, secretReadIsTransient(err), "%v", err)
	})

	t.Run("no connection", func(t *testing.T) {
		service, err := secretmanager.NewService(context.Background(),
			option.WithEndpoint("http://127.0.0.1:1"), option.WithoutAuthentication())
		require.NoError(t, err)

		_, err = accessSecretVersion(context.Background(), service, testVersionName)
		assert.True(t, secretReadIsTransient(err), "%v", err)
	})
}
