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
	"xprem/internal/secretcache"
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

// expireSecretsAtOnce makes every known secret due for a refresh. The channel
// gets one value per finished read: a test receives the ones of the refreshes
// it started, so that none outlives it.
func expireSecretsAtOnce(t *testing.T) <-chan struct{} {
	t.Helper()
	reads := make(chan struct{}, 10)
	previous := secretCache
	secretCache = secretcache.New(0, func(secretName string) (string, error) {
		defer func() { reads <- struct{}{} }()
		return readSecret(secretName)
	}, secretReadIsTransient)
	t.Cleanup(func() { secretCache = previous })
	return reads
}

func writeSecretsManagerError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": code, "message": code})
}

func TestFetchSecretServesTheLastValueWhileTheReadHangs(t *testing.T) {
	var hang atomic.Bool
	release := make(chan struct{})
	useFakeSecretsManager(t, func(w http.ResponseWriter, _ *http.Request) {
		if hang.Load() {
			<-release
			writeSecretString(w, "new")
			return
		}
		writeSecretString(w, "old")
	})
	reads := expireSecretsAtOnce(t)
	assert.Equal(t, "old", FetchSecret(testSecretName))
	<-reads

	hang.Store(true)
	served := make(chan string, 1)
	go func() { served <- FetchSecret(testSecretName) }()
	select {
	case value := <-served:
		assert.Equal(t, "old", value)
	case <-time.After(5 * time.Second):
		t.Error("a known secret waited for the read")
	}

	close(release)
	<-reads
	assert.Eventually(t, func() bool { return FetchSecret(testSecretName) == "new" }, 5*time.Second, time.Millisecond)
	// The call that got the new value started a refresh too.
	<-reads
}

func TestFetchSecretServesTheLastValueWhenTheReadFails(t *testing.T) {
	var failing atomic.Bool
	useFakeSecretsManager(t, func(w http.ResponseWriter, _ *http.Request) {
		if failing.Load() {
			writeSecretsManagerError(w, http.StatusInternalServerError, "InternalServiceError")
			return
		}
		writeSecretString(w, "old")
	})
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	reads := expireSecretsAtOnce(t)
	assert.Equal(t, "old", FetchSecret(testSecretName))
	<-reads

	// The failed refresh neither exits the process nor drops the value.
	failing.Store(true)
	assert.Equal(t, "old", FetchSecret(testSecretName))
	<-reads
	// Long enough for the outcome of that refresh to be in place.
	for end := time.Now().Add(200 * time.Millisecond); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		assert.Equal(t, "old", FetchSecret(testSecretName))
	}
}

func TestFetchSecretRecoversFromADeniedFirstRead(t *testing.T) {
	var denied atomic.Bool
	denied.Store(true)
	useFakeSecretsManager(t, func(w http.ResponseWriter, _ *http.Request) {
		if denied.Load() {
			writeSecretsManagerError(w, http.StatusBadRequest, "AccessDeniedException")
			return
		}
		writeSecretString(w, "key")
	})

	assert.Empty(t, FetchSecret(testSecretName))
	denied.Store(false)
	assert.Equal(t, "key", FetchSecret(testSecretName))
}

func TestCheckSecretFailsOnARefusalNotOnAnOutage(t *testing.T) {
	status, code := http.StatusBadRequest, "AccessDeniedException"
	useFakeSecretsManager(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSecretsManagerError(w, status, code)
	})
	t.Setenv("AWS_MAX_ATTEMPTS", "1")

	assert.ErrorContains(t, CheckSecret(testSecretName), testSecretName)
	status, code = http.StatusInternalServerError, "InternalServiceError"
	assert.NoError(t, CheckSecret(testSecretName))
}

func TestSecretReadIsTransientOnlyForAnOutage(t *testing.T) {
	answers := map[string]struct {
		handler   http.HandlerFunc
		transient bool
	}{
		"server error": {func(w http.ResponseWriter, _ *http.Request) {
			writeSecretsManagerError(w, http.StatusInternalServerError, "InternalServiceError")
		}, true},
		"throttling": {func(w http.ResponseWriter, _ *http.Request) {
			writeSecretsManagerError(w, http.StatusBadRequest, "ThrottlingException")
		}, true},
		"connection closed": {func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if assert.NoError(t, err) {
				_ = conn.Close()
			}
		}, true},
		"access denied": {func(w http.ResponseWriter, _ *http.Request) {
			writeSecretsManagerError(w, http.StatusBadRequest, "AccessDeniedException")
		}, false},
		"secret deleted": {func(w http.ResponseWriter, _ *http.Request) {
			writeSecretsManagerError(w, http.StatusBadRequest, "ResourceNotFoundException")
		}, false},
		"no secret string": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			_, _ = w.Write([]byte(`{"Name":"` + testSecretName + `"}`))
		}, false},
		"empty secret string": {func(w http.ResponseWriter, _ *http.Request) {
			writeSecretString(w, "")
		}, false},
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			useFakeSecretsManager(t, answer.handler)
			t.Setenv("AWS_MAX_ATTEMPTS", "1")

			_, err := readSecret(testSecretName)
			assert.Error(t, err)
			assert.Equal(t, answer.transient, secretReadIsTransient(err), "%v", err)
		})
	}

	t.Run("no answer in time", func(t *testing.T) {
		release := make(chan struct{})
		useFakeSecretsManager(t, func(http.ResponseWriter, *http.Request) { <-release })
		defer close(release)
		previous := secretAccessTimeout
		secretAccessTimeout = 100 * time.Millisecond
		defer func() { secretAccessTimeout = previous }()

		_, err := readSecret(testSecretName)
		assert.True(t, secretReadIsTransient(err), "%v", err)
	})

	t.Run("no connection", func(t *testing.T) {
		useFakeSecretsManager(t, nil)
		t.Setenv("AWS_ENDPOINT_URL_SECRETS_MANAGER", "http://127.0.0.1:1")
		t.Setenv("AWS_MAX_ATTEMPTS", "1")

		_, err := readSecret(testSecretName)
		assert.True(t, secretReadIsTransient(err), "%v", err)
	})
}
