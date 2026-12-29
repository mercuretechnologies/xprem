package signingkeytest

import (
	stdcrypto "crypto"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"xprem/config"
	"xprem/internal/crypto"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// AWSKMS is a fake AWS KMS.
type AWSKMS struct {
	mu       sync.Mutex
	keys     map[string]*rsa.PrivateKey
	refusing map[string]bool
	signs    map[string]int
	// OnSign runs before each signature.
	OnSign func()
}

var startAWSKMS = sync.OnceValue(func() *AWSKMS {
	fake := &AWSKMS{keys: map[string]*rsa.PrivateKey{}, refusing: map[string]bool{}, signs: map[string]int{}}
	server := httptest.NewServer(fake)
	for name, value := range map[string]string{
		"AWS_ENDPOINT_URL_KMS": server.URL, "AWS_ACCESS_KEY_ID": "test", "AWS_SECRET_ACCESS_KEY": "test", "AWS_MAX_ATTEMPTS": "1", "AWS_PROFILE": "",
	} {
		os.Setenv(name, value)
	}
	return fake
})

// UseAWSKMS returns the one fake of the process: the server keeps its first
// KMS client.
func UseAWSKMS(t *testing.T) *AWSKMS {
	fake := startAWSKMS()
	t.Cleanup(func() { fake.OnSign = nil })
	return fake
}

func (f *AWSKMS) NewKey(t *testing.T) config.KeysConfig {
	_, privateKeyPEM := keyPair(t)
	privateKey, err := crypto.ParseRSAPrivateKeyPEM(privateKeyPEM)
	require.NoError(t, err)
	return f.addKey(privateKey)
}

// CopyKey makes the same key answer at another address, as an imported key can.
func (f *AWSKMS) CopyKey(keys config.KeysConfig) config.KeysConfig {
	return f.addKey(f.keys[keys.KMSKeyAddress])
}

func (f *AWSKMS) addKey(privateKey *rsa.PrivateKey) config.KeysConfig {
	address := "arn:aws:kms:eu-west-1:123456789012:key/" + uuid.NewString()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[address] = privateKey
	return config.KeysConfig{Mode: config.KeysModeKMS, KMSKeyAddress: address}
}

func (f *AWSKMS) RefuseToSign(keys config.KeysConfig, refuse bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refusing[keys.KMSKeyAddress] = refuse
}

// Signatures counts the signatures asked with a key.
func (f *AWSKMS) Signatures(keys config.KeysConfig) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.signs[keys.KMSKeyAddress]
}

func (f *AWSKMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		KeyId, MessageType, SigningAlgorithm string
		Message                              []byte
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	signing := strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".Sign")
	f.mu.Lock()
	key := f.keys[request.KeyId]
	refused := key == nil || (signing && f.refusing[request.KeyId])
	if signing {
		f.signs[request.KeyId]++
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	if refused {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"__type": "AccessDeniedException"})
		return
	}
	if !signing {
		publicKey, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"PublicKey": publicKey, "KeyUsage": "SIGN_VERIFY", "SigningAlgorithms": []string{"RSASSA_PSS_SHA_256", "RSASSA_PKCS1_V1_5_SHA_256"},
		})
		return
	}
	if f.OnSign != nil {
		f.OnSign()
	}
	if request.MessageType != "DIGEST" || request.SigningAlgorithm != "RSASSA_PKCS1_V1_5_SHA_256" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	signature, _ := rsa.SignPKCS1v15(nil, key, stdcrypto.SHA256, request.Message)
	_ = json.NewEncoder(w).Encode(map[string]any{"Signature": signature})
}
