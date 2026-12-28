package keyStore

import (
	"errors"
	"fmt"
	"xprem/config"
	"xprem/internal/crypto"
	"xprem/internal/providers/aws"
	"xprem/internal/providers/gcp"
)

var ErrUnknownSigningKey = errors.New("unknown or retired signing key")

// PrivateSigningKey returns the PEM private key of one signing key of the app,
// the main one or an additional one.
func PrivateSigningKey(app config.AppConfig, keyID string) (string, error) {
	if !app.HasSigningKey(keyID) {
		return "", ErrUnknownSigningKey
	}
	if keyID == config.MainSigningKeyID {
		private := MainPrivateKey(app)
		if private == "" {
			return "", errors.New("could not load the app signing key")
		}
		return private, nil
	}
	if app.Keys.Mode == config.KeysModeDatabase {
		return unseal(app.AdditionalSigningKeys[keyID].SealedPrivateKey, additionalKeyAAD(app.Id, keyID, false))
	}
	_, privateSecret := SecretNames(app, keyID)
	return ReadSecret(app.Keys.Mode, privateSecret)
}

// SealAdditionalKey seals what mode=database stores of an additional key.
func SealAdditionalKey(appID, keyID, certificate, privateKey string) (config.SigningKey, error) {
	master := []byte(ReadDBKeysMasterKey())
	cert, err := crypto.SealAESGCM([]byte(certificate), master, additionalKeyAAD(appID, keyID, true))
	if err != nil {
		return config.SigningKey{}, err
	}
	private, err := crypto.SealAESGCM([]byte(privateKey), master, additionalKeyAAD(appID, keyID, false))
	if err != nil {
		return config.SigningKey{}, err
	}
	return config.SigningKey{SealedCertificate: cert, SealedPrivateKey: private}, nil
}

// AdditionalKeyCertificate opens the certificate sealed by SealAdditionalKey.
func AdditionalKeyCertificate(app config.AppConfig, keyID string) (string, error) {
	return unseal(app.AdditionalSigningKeys[keyID].SealedCertificate, additionalKeyAAD(app.Id, keyID, true))
}

func unseal(sealed string, aad []byte) (string, error) {
	pem, err := crypto.UnsealAESGCM(sealed, []byte(ReadDBKeysMasterKey()), aad)
	return string(pem), err
}

// Additional keys have distinct AAD even within the same app. Both IDs are
// server-issued UUIDs. The main key keeps its historical AppKeyAAD.
func additionalKeyAAD(appID, keyID string, public bool) []byte {
	return AppKeyAAD(appID+"|"+keyID, public)
}

// SecretNames returns the names of the two secrets that hold a signing key of
// an aws-secrets-manager or gcp-secret-manager app.
func SecretNames(app config.AppConfig, keyID string) (public, private string) {
	if keyID != config.MainSigningKeyID {
		key := app.AdditionalSigningKeys[keyID]
		return key.PublicSecret, key.PrivateSecret
	}
	switch app.Keys.Mode {
	case config.KeysModeAWSSM:
		return app.Keys.PublicSecretId, app.Keys.PrivateSecretId
	case config.KeysModeGCPSM:
		return app.Keys.PublicSecretVersionName, app.Keys.PrivateSecretVersionName
	}
	return "", ""
}

// ReadSecret returns the value of a secret of the mode's manager, from memory
// when it was read recently. Unlike aws.FetchSecret it never exits the
// process: an unreadable key must only fail the requests that ask for it.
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
