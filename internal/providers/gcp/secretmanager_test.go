package gcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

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

func TestForgetSecretMakesTheNextFetchReadAgain(t *testing.T) {
	const versionName = "projects/p/secrets/xprem-public/versions/latest"
	current := "first version"
	service := newFakeSecretManager(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"payload": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte(current))},
		})
	})
	initSecretManager.Do(func() {})
	secretManagerService, secretManagerErr = service, nil
	t.Cleanup(func() {
		secretCache.Delete(versionName)
		secretManagerService, secretManagerErr = nil, nil
		initSecretManager = sync.Once{}
	})

	require.Equal(t, "first version", FetchSecret(versionName))

	// "latest" now points at a new version, but the read is still cached.
	current = "second version"
	require.Equal(t, "first version", FetchSecret(versionName))

	ForgetSecret(versionName)
	assert.Equal(t, "second version", FetchSecret(versionName))
}
