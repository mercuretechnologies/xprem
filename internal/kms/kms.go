// Package kms signs with keys that never leave AWS KMS, Google Cloud KMS or
// Azure Key Vault. A key is named by its address, see
// config.ValidateKMSKeyAddress.
package kms

import (
	"context"
	stdcrypto "crypto"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
	"xprem/config"
	"xprem/internal/providers/aws"
	"xprem/internal/providers/azure"
	"xprem/internal/providers/gcp"
)

const (
	callTimeout = 10 * time.Second
	// How long the manifest requests of a key are refused after its service
	// failed to sign one, without asking it again.
	pauseAfterFailure = 10 * time.Second
)

type failedSignature struct {
	err     error
	retryAt time.Time
}

var failedSignatures sync.Map // key address -> failedSignature

// SignManifestDigest signs for a device: after a failure it fails at once until
// the pause ends.
func SignManifestDigest(keyAddress string, sha256Digest []byte) ([]byte, error) {
	if last, failed := failedSignatures.Load(keyAddress); failed && time.Now().Before(last.(failedSignature).retryAt) {
		return nil, last.(failedSignature).err
	}
	signature, err := signDigest(keyAddress, sha256Digest)
	if err != nil {
		failedSignatures.Store(keyAddress, failedSignature{err: err, retryAt: time.Now().Add(pauseAfterFailure)})
	}
	return signature, err
}

// Key is a crypto.Signer for an operator's request: it always asks the service,
// and its failures are not answered to the devices.
type Key struct {
	address   string
	publicKey *rsa.PublicKey
}

func ReadKey(keyAddress string) (*Key, error) {
	publicKey, err := callWithTimeout(func(ctx context.Context) (*rsa.PublicKey, error) {
		switch config.KMSServiceOf(keyAddress) {
		case config.KMSServiceAWS:
			return aws.ReadKMSPublicKey(ctx, keyAddress)
		case config.KMSServiceGoogle:
			return gcp.ReadKMSPublicKey(ctx, keyAddress)
		case config.KMSServiceAzure:
			return azure.ReadKeyVaultPublicKey(ctx, keyAddress)
		}
		return nil, config.ValidateKMSKeyAddress(keyAddress, "kmsKeyAddress")
	})
	if err != nil {
		return nil, fmt.Errorf("could not read the public key of %s: %w", keyAddress, err)
	}
	return &Key{address: keyAddress, publicKey: publicKey}, nil
}

func (k *Key) Public() stdcrypto.PublicKey { return k.publicKey }

func (k *Key) Sign(_ io.Reader, digest []byte, opts stdcrypto.SignerOpts) ([]byte, error) {
	if _, isPSS := opts.(*rsa.PSSOptions); isPSS || opts.HashFunc() != stdcrypto.SHA256 {
		return nil, fmt.Errorf("%s only signs RSASSA-PKCS1-v1_5 with SHA-256", k.address)
	}
	return signDigest(k.address, digest)
}

func signDigest(keyAddress string, sha256Digest []byte) ([]byte, error) {
	signature, err := callWithTimeout(func(ctx context.Context) ([]byte, error) {
		switch config.KMSServiceOf(keyAddress) {
		case config.KMSServiceAWS:
			return aws.SignWithKMS(ctx, keyAddress, sha256Digest)
		case config.KMSServiceGoogle:
			return gcp.SignWithKMS(ctx, keyAddress, sha256Digest)
		case config.KMSServiceAzure:
			return azure.SignWithKeyVault(ctx, keyAddress, sha256Digest)
		}
		return nil, config.ValidateKMSKeyAddress(keyAddress, "kmsKeyAddress")
	})
	if err == nil && len(signature) == 0 {
		err = errors.New("the service returned no signature")
	}
	if err != nil {
		return nil, fmt.Errorf("could not sign with %s: %w", keyAddress, err)
	}
	failedSignatures.Delete(keyAddress)
	return signature, nil
}

// callWithTimeout does not rely on the call to stop with its context: the
// Google client refreshes its access token without it.
func callWithTimeout[T any](call func(ctx context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := call(ctx)
		done <- outcome{value, err}
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}
