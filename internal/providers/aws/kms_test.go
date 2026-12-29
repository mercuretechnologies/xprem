package aws

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"xprem/internal/crypto"

	"github.com/stretchr/testify/require"
)

func TestReadKMSPublicKeyRefusesAKeyThatDoesNotSign(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Contains(t, r.Header.Get("Authorization"), "/us-gov-west-1/kms/", "the region comes from the ARN")
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, _ = w.Write([]byte(`{"KeySpec":"RSA_2048","KeyUsage":"ENCRYPT_DECRYPT","EncryptionAlgorithms":["RSAES_OAEP_SHA_256"]}`))
	}))
	defer server.Close()
	kmsClient.Store(nil)
	defer kmsClient.Store(nil)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ENDPOINT_URL_KMS", server.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

	_, err := ReadKMSPublicKey(t.Context(), "arn:aws-us-gov:kms:us-gov-west-1:123456789012:key/encryption")
	var unsuitable *crypto.UnsuitableKeyError
	require.ErrorAs(t, err, &unsuitable)
	require.Contains(t, unsuitable.Reason, "ENCRYPT_DECRYPT")
}

func TestKMSClientIsRetriedAfterAFailure(t *testing.T) {
	kmsClient.Store(nil)
	defer kmsClient.Store(nil)
	t.Setenv("AWS_PROFILE", "not-configured-yet")
	_, err := getKMSClient()
	require.Error(t, err)
	t.Setenv("AWS_PROFILE", "")
	_, err = getKMSClient()
	require.NoError(t, err)
}
