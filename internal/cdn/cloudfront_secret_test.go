package cdn

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"xprem/internal/providers/aws"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudfrontStaysSelectedWhileItsSecretIsDenied(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})

	var denied atomic.Bool
	denied.Store(true)
	manager := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		if denied.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"AccessDeniedException"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"SecretString": string(keyPEM)})
	}))
	t.Cleanup(manager.Close)

	clearCDNEnv(t)
	// Another CDN mode is available, and must not take over.
	setS3CDNEnv(t)
	t.Setenv("AWS_ENDPOINT_URL_SECRETS_MANAGER", manager.URL)
	t.Setenv("CLOUDFRONT_DOMAIN", "cdn.example.com")
	t.Setenv("CLOUDFRONT_KEY_PAIR_ID", "KEYPAIR")
	secretName := uuid.NewString()
	t.Setenv("AWSSM_CLOUDFRONT_PRIVATE_KEY_SECRET_ID", secretName)
	ResetCDNInstance()
	t.Cleanup(ResetCDNInstance)

	require.Equal(t, "cloudfront", ResolvedType())
	url, err := GetCDN().ComputeRedirectionURLForBlob("app-1", "hash")
	assert.Error(t, err)
	assert.Empty(t, url)

	denied.Store(false)
	// Ends the pause that follows a failed read.
	_, err = aws.FetchFreshSecret(secretName)
	require.NoError(t, err)
	url, err = GetCDN().ComputeRedirectionURLForBlob("app-1", "hash")
	require.NoError(t, err)
	assert.Contains(t, url, "https://cdn.example.com/app-1/cas/hash?")
	assert.Contains(t, url, "Signature=")
}
