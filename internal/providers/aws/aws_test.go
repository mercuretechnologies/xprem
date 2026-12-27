package aws

import (
	"encoding/json"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestApplyS3ClientOptionsUsesPathStyleWhenEnabled(t *testing.T) {
	os.Setenv("AWS_S3_FORCE_PATH_STYLE", "true")
	defer os.Unsetenv("AWS_S3_FORCE_PATH_STYLE")

	options := s3.Options{}
	applyS3ClientOptions(&options)

	assert.True(t, options.UsePathStyle)
}

func TestApplyS3ClientOptionsUsesVirtualHostStyleByDefault(t *testing.T) {
	os.Unsetenv("AWS_S3_FORCE_PATH_STYLE")

	options := s3.Options{}
	applyS3ClientOptions(&options)

	assert.False(t, options.UsePathStyle)
}

const testSecretName = "xprem/private-key"

func useFakeSecretsManager(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_SECRETS_MANAGER", server.URL)
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	// Keeps the machine's own AWS profile out of the test.
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	secretCache.Clear()
}

func fetchSecretWithin(timeout time.Duration, secretName string) string {
	previous := secretAccessTimeout
	secretAccessTimeout = timeout
	defer func() { secretAccessTimeout = previous }()
	return FetchSecret(secretName)
}

func writeSecretString(w http.ResponseWriter, value string) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	_ = json.NewEncoder(w).Encode(map[string]string{"Name": testSecretName, "SecretString": value})
}

func TestFetchSecretReadsTheSecretString(t *testing.T) {
	useFakeSecretsManager(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "secretsmanager.GetSecretValue", r.Header.Get("X-Amz-Target"))
		writeSecretString(w, "key")
	})

	assert.Equal(t, "key", FetchSecret(testSecretName))
}

func TestFetchSecretReturnsNothingWhenTheFirstReadTimesOut(t *testing.T) {
	release := make(chan struct{})
	useFakeSecretsManager(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)

	assert.Empty(t, fetchSecretWithin(100*time.Millisecond, testSecretName))
}

func TestFetchSecretServesTheLastValueWhenTheReadTimesOut(t *testing.T) {
	var hang atomic.Bool
	release := make(chan struct{})
	useFakeSecretsManager(t, func(w http.ResponseWriter, _ *http.Request) {
		if hang.Load() {
			<-release
		}
		writeSecretString(w, "new")
	})
	defer close(release)
	secretCache.Store(testSecretName, cachedSecret{value: "old", fetchedAt: time.Now().Add(-2 * secretCacheTTL)})

	hang.Store(true)
	assert.Equal(t, "old", fetchSecretWithin(100*time.Millisecond, testSecretName))

	// The timed out read did not renew the entry, so the next call reads again.
	hang.Store(false)
	assert.Equal(t, "new", FetchSecret(testSecretName))
}

func TestFetchSecretDoesNotTimeTheConfigurationLoad(t *testing.T) {
	useFakeSecretsManager(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSecretString(w, "key")
	})
	// In auto mode the SDK asks the metadata service for the region while it
	// loads the configuration: a token request, then the region request.
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "60")
		_, _ = w.Write([]byte(`{"region":"eu-west-1"}`))
	}))
	t.Cleanup(metadata.Close)
	t.Setenv("AWS_DEFAULTS_MODE", "auto")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "false")
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", metadata.URL)

	assert.Equal(t, "key", fetchSecretWithin(400*time.Millisecond, testSecretName))
}
