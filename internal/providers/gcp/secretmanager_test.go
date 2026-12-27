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

func TestForgetSecretMakesTheNextFetchReadAgain(t *testing.T) {
	const versionName = "projects/p/secrets/xprem-public/versions/latest"
	var current atomic.Value
	current.Store("first version")
	useFakeSecretManager(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSecretPayload(w, current.Load().(string))
	})

	require.Equal(t, "first version", FetchSecret(versionName))

	// "latest" now points at a new version, but the read is still cached.
	current.Store("second version")
	require.Equal(t, "first version", FetchSecret(versionName))

	ForgetSecret(versionName)
	assert.Equal(t, "second version", FetchSecret(versionName))
}
