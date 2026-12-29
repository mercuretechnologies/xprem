package gcp

import (
	stdcrypto "crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"xprem/internal/crypto"

	"github.com/stretchr/testify/require"
	cloudkms "google.golang.org/api/cloudkms/v1"
	"google.golang.org/api/option"
)

func TestSignWithCloudKMS(t *testing.T) {
	const keyVersion = "projects/p/locations/europe-west1/keyRings/r/cryptoKeys/k/cryptoKeyVersions/2"
	publicKeyPEM, privateKeyPEM, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	privateKey, err := crypto.ParseRSAPrivateKeyPEM(privateKeyPEM)
	require.NoError(t, err)
	algorithm := "RSA_SIGN_PKCS1_2048_SHA256"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/" + keyVersion + "/publicKey":
			_ = json.NewEncoder(w).Encode(map[string]string{"pem": publicKeyPEM, "algorithm": algorithm})
		case "/v1/" + keyVersion + ":asymmetricSign":
			var request struct{ Digest struct{ Sha256 []byte } }
			_ = json.NewDecoder(r.Body).Decode(&request)
			signature, _ := rsa.SignPKCS1v15(nil, privateKey, stdcrypto.SHA256, request.Digest.Sha256)
			_ = json.NewEncoder(w).Encode(map[string]string{"signature": base64.StdEncoding.EncodeToString(signature)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	service, err := cloudkms.NewService(t.Context(), option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	cloudKMS.Store(service)
	defer cloudKMS.Store(nil)

	publicKey, err := ReadKMSPublicKey(t.Context(), keyVersion)
	require.NoError(t, err)
	digest := sha256.Sum256([]byte("manifest"))
	signature, err := SignWithKMS(t.Context(), keyVersion, digest[:])
	require.NoError(t, err)
	require.NoError(t, rsa.VerifyPKCS1v15(publicKey, stdcrypto.SHA256, digest[:], signature))

	for _, algorithm = range []string{"RSA_SIGN_PSS_2048_SHA256", "RSA_SIGN_PKCS1_4096_SHA512", "EC_SIGN_P256_SHA256"} {
		_, err = ReadKMSPublicKey(t.Context(), keyVersion)
		var unsuitable *crypto.UnsuitableKeyError
		require.ErrorAs(t, err, &unsuitable, algorithm)
	}
}

func TestCloudKMSClientIsRetriedAfterAFailure(t *testing.T) {
	cloudKMS.Store(nil)
	defer cloudKMS.Store(nil)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_B64", "not base64")
	_, err := getCloudKMS()
	require.Error(t, err)
	credentials := `{"type":"authorized_user","client_id":"id","client_secret":"secret","refresh_token":"token"}`
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_B64", base64.StdEncoding.EncodeToString([]byte(credentials)))
	_, err = getCloudKMS()
	require.NoError(t, err)
}
