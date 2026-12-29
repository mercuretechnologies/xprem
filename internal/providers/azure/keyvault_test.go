package azure

import (
	"context"
	stdcrypto "crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"xprem/internal/crypto"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
	"github.com/stretchr/testify/require"
)

type fakeVault struct{ handler http.HandlerFunc }

func (v fakeVault) Do(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	if request.Body == nil {
		request.Body = http.NoBody
	}
	v.handler(recorder, request)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

type fakeEntraIdentity struct{ err error }

func (identity fakeEntraIdentity) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "entra-token", ExpiresOn: time.Now().Add(time.Hour)}, identity.err
}

func TestSignWithKeyVault(t *testing.T) {
	const keyPath = "/keys/my-key/0123456789abcdef0123456789abcdef"
	const keyIdentifier = "https://my-vault.vault.azure.net" + keyPath
	_, privateKeyPEM, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	privateKey, err := crypto.ParseRSAPrivateKeyPEM(privateKeyPEM)
	require.NoError(t, err)
	keyType, operations := "RSA", []string{"sign", "verify"}
	base64URL := base64.RawURLEncoding
	vault := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Header.Get("Authorization") != "Bearer entra-token":
			w.Header().Set("WWW-Authenticate", `Bearer authorization="https://login.microsoftonline.com/tenant", resource="https://vault.azure.net"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Host != "my-vault.vault.azure.net":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == keyPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"key": map[string]any{
				"kty": keyType, "key_ops": operations,
				"n": base64URL.EncodeToString(privateKey.N.Bytes()),
				"e": base64URL.EncodeToString(big.NewInt(int64(privateKey.E)).Bytes()),
			}})
		case r.Method == http.MethodPost && r.URL.Path == keyPath+"/sign":
			var request struct{ Alg, Value string }
			_ = json.NewDecoder(r.Body).Decode(&request)
			require.Equal(t, "RS256", request.Alg)
			digest, _ := base64URL.DecodeString(request.Value)
			signature, _ := rsa.SignPKCS1v15(nil, privateKey, stdcrypto.SHA256, digest)
			_ = json.NewEncoder(w).Encode(map[string]string{"value": base64URL.EncodeToString(signature)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
	keyVaultClients.Clear()
	identity := fakeEntraIdentity{err: errors.New("certificate file not found")}
	newKeyVaultCredential = func() (azcore.TokenCredential, error) { return identity, nil }
	keyVaultClientOptions = &azkeys.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: fakeVault{vault}}}

	digest := sha256.Sum256([]byte("manifest"))
	_, err = SignWithKeyVault(t.Context(), keyIdentifier, digest[:])
	require.ErrorIs(t, err, identity.err)
	identity.err = nil
	signature, err := SignWithKeyVault(t.Context(), keyIdentifier, digest[:])
	require.NoError(t, err)
	publicKey, err := ReadKeyVaultPublicKey(t.Context(), keyIdentifier)
	require.NoError(t, err)
	require.NoError(t, rsa.VerifyPKCS1v15(publicKey, stdcrypto.SHA256, digest[:], signature))

	var unsuitable *crypto.UnsuitableKeyError
	operations = []string{"encrypt", "decrypt"}
	_, err = ReadKeyVaultPublicKey(t.Context(), keyIdentifier)
	require.ErrorAs(t, err, &unsuitable)
	keyType, operations = "EC", []string{"sign"}
	_, err = ReadKeyVaultPublicKey(t.Context(), keyIdentifier)
	require.ErrorAs(t, err, &unsuitable)
}
