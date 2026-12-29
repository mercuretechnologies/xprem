package gcp

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"xprem/internal/crypto"

	cloudkms "google.golang.org/api/cloudkms/v1"
)

var getCloudKMS = sync.OnceValues(func() (*cloudkms.Service, error) {
	opts, err := clientOptions()
	if err != nil {
		return nil, err
	}
	service, err := cloudkms.NewService(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("error initializing Cloud KMS client: %w", err)
	}
	return service, nil
})

func ReadKMSPublicKey(ctx context.Context, keyVersionName string) (*rsa.PublicKey, error) {
	service, err := getCloudKMS()
	if err != nil {
		return nil, err
	}
	answer, err := service.Projects.Locations.KeyRings.CryptoKeys.CryptoKeyVersions.GetPublicKey(keyVersionName).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(answer.Algorithm, "RSA_SIGN_PKCS1_") || !strings.HasSuffix(answer.Algorithm, "_SHA256") {
		return nil, &crypto.UnsuitableKeyError{Reason: "its algorithm is " + answer.Algorithm}
	}
	return crypto.ParseRSAPublicKeyPEM(answer.Pem)
}

func SignWithKMS(ctx context.Context, keyVersionName string, sha256Digest []byte) ([]byte, error) {
	service, err := getCloudKMS()
	if err != nil {
		return nil, err
	}
	answer, err := service.Projects.Locations.KeyRings.CryptoKeys.CryptoKeyVersions.AsymmetricSign(keyVersionName, &cloudkms.AsymmetricSignRequest{
		Digest: &cloudkms.Digest{Sha256: base64.StdEncoding.EncodeToString(sha256Digest)},
	}).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(answer.Signature)
}
