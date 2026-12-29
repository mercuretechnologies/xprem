package keyStore

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"xprem/config"
	"xprem/internal/crypto"
	"xprem/internal/kms"
	"xprem/internal/providers/aws"
	"xprem/internal/providers/gcp"
)

var ErrUnknownSigningKey = errors.New("unknown or retired signing key")

// A SecretReader reads a secret of AWS Secrets Manager or Google Secret
// Manager by its name. It is ReadSecret, or ReadFreshSecret for a caller that
// must not act on a value read earlier.
type SecretReader = func(mode config.KeysMode, secretName string) (string, error)

// PrivateSigningKey returns the PEM private key the app signs a manifest with.
// Secrets come from memory when they were read recently.
func PrivateSigningKey(app config.AppConfig, keyID string) (string, error) {
	return ReadPrivateKey(app, keyID, ReadSecret)
}

// ContentSigner signs contents with one key of an app, whether the server holds
// the private key or asks a key management service for each signature.
type ContentSigner struct {
	// KeyFingerprint changes when the app signs with another key.
	KeyFingerprint string
	// Sign returns a base64 RSASSA-PKCS1-v1_5 SHA-256 signature.
	Sign func(content []byte) (string, error)
}

func NewContentSigner(app config.AppConfig, keyID string) (ContentSigner, error) {
	signingKey, exists := app.SigningKey(keyID)
	if exists && signingKey.Keys.Mode == config.KeysModeKMS {
		return newKMSContentSigner(signingKey.Keys.KMSKeyAddress)
	}
	privateKeyPEM, err := PrivateSigningKey(app, keyID)
	if err != nil {
		return ContentSigner{}, err
	}
	fingerprint, err := crypto.CreateHash([]byte(privateKeyPEM), "sha256", "hex")
	return ContentSigner{KeyFingerprint: fingerprint, Sign: func(content []byte) (string, error) {
		return crypto.SignRSASHA256(string(content), privateKeyPEM)
	}}, err
}

func newKMSContentSigner(keyAddress string) (ContentSigner, error) {
	// An address names one key for good, so it tells keys apart by itself.
	fingerprint, err := crypto.CreateHash([]byte(keyAddress), "sha256", "hex")
	return ContentSigner{KeyFingerprint: fingerprint, Sign: func(content []byte) (string, error) {
		digest := sha256.Sum256(content)
		signature, err := kms.SignManifestDigest(keyAddress, digest[:])
		return base64.StdEncoding.EncodeToString(signature), err
	}}, err
}

// ReadPublicKey returns the PEM public key of one signing key of the app, the
// main one or an additional one, in every keys mode but key-management-service,
// whose keys are read with kms.ReadKey.
func ReadPublicKey(app config.AppConfig, keyID string, readSecret SecretReader) (string, error) {
	return readKey(app, keyID, true, readSecret)
}

// ReadPrivateKey is ReadPublicKey for the private key.
func ReadPrivateKey(app config.AppConfig, keyID string, readSecret SecretReader) (string, error) {
	return readKey(app, keyID, false, readSecret)
}

func readKey(app config.AppConfig, keyID string, wantPublicKey bool, readSecret SecretReader) (string, error) {
	signingKey, exists := app.SigningKey(keyID)
	if !exists {
		return "", ErrUnknownSigningKey
	}
	source := signingKey.Keys.PrivateKeySource()
	if wantPublicKey {
		source = signingKey.Keys.PublicKeySource()
	}
	var keyPEM string
	var err error
	switch signingKey.Keys.Mode {
	case config.KeysModeLocal:
		keyPEM = readPEMFile(source)
	case config.KeysModeEnvironment:
		keyPEM = decodeB64(source)
	case config.KeysModeDatabase:
		keyPEM, err = unseal(source, sealedKeyAAD(app.Id, keyID, wantPublicKey))
	case config.KeysModeAWSSM, config.KeysModeGCPSM:
		keyPEM, err = readSecret(signingKey.Keys.Mode, source)
	}
	if err == nil && keyPEM == "" {
		err = errors.New("could not load the app signing key")
	}
	return keyPEM, err
}

// SealKeyPair encrypts a key pair with the master key, the way mode=database
// stores it.
func SealKeyPair(appID, keyID, publicKeyPEM, privateKeyPEM string) (config.KeysConfig, error) {
	masterKey := []byte(ReadDBKeysMasterKey())
	sealedPublicKey, err := crypto.SealAESGCM([]byte(publicKeyPEM), masterKey, sealedKeyAAD(appID, keyID, true))
	if err != nil {
		return config.KeysConfig{}, err
	}
	sealedPrivateKey, err := crypto.SealAESGCM([]byte(privateKeyPEM), masterKey, sealedKeyAAD(appID, keyID, false))
	if err != nil {
		return config.KeysConfig{}, err
	}
	return config.KeysConfig{Mode: config.KeysModeDatabase, SealedPublicKey: sealedPublicKey, SealedPrivateKey: sealedPrivateKey}, nil
}

func unseal(sealedKey string, aad []byte) (string, error) {
	keyPEM, err := crypto.UnsealAESGCM(sealedKey, []byte(ReadDBKeysMasterKey()), aad)
	return string(keyPEM), err
}

// sealedKeyAAD is AppKeyAAD for one key of the app: a sealed key only opens
// for the app and the key ID it was sealed for. The main key keeps the value
// it had when an app had a single key. The other IDs are server-issued UUIDs.
func sealedKeyAAD(appID, keyID string, isPublicKey bool) []byte {
	if keyID != config.MainSigningKeyID {
		appID += "|" + keyID
	}
	return AppKeyAAD(appID, isPublicKey)
}

// ReadSecret returns the value of a secret of the mode's manager, from memory
// when it was read recently.
func ReadSecret(mode config.KeysMode, name string) (string, error) {
	var value string
	var err error
	switch mode {
	case config.KeysModeAWSSM:
		value, err = aws.ReadSecret(name)
	case config.KeysModeGCPSM:
		value = gcp.FetchSecret(name)
	}
	return readableSecret(name, value, err)
}

// ReadSecretWithoutRecordingFailure is ReadSecret for a check that signs
// nothing: were its failure recorded, manifest requests would be answered with it.
func ReadSecretWithoutRecordingFailure(mode config.KeysMode, name string) (string, error) {
	var value string
	var err error
	switch mode {
	case config.KeysModeAWSSM:
		value, err = aws.ReadSecretWithoutRecordingFailure(name)
	case config.KeysModeGCPSM:
		value, err = gcp.ReadSecretWithoutRecordingFailure(name)
	}
	return readableSecret(name, value, err)
}

// ReadFreshSecret is ReadSecret with a read from the manager, whatever memory
// holds.
func ReadFreshSecret(mode config.KeysMode, name string) (string, error) {
	var value string
	var err error
	switch mode {
	case config.KeysModeAWSSM:
		value, err = aws.FetchFreshSecret(name)
	case config.KeysModeGCPSM:
		value, err = gcp.FetchFreshSecret(name)
	}
	return readableSecret(name, value, err)
}

func readableSecret(name, value string, err error) (string, error) {
	if err != nil || value == "" {
		return "", fmt.Errorf("secret %q could not be read", name)
	}
	return value, nil
}
