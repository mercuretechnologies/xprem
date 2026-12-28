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

// A secretReader is ReadSecret, or ReadFreshSecret for a caller that must not
// act on an old value.
type secretReader = func(mode config.KeysMode, name string) (string, error)

// PrivateSigningKey returns the PEM private key the app signs with.
func PrivateSigningKey(app config.AppConfig, keyID string) (string, error) {
	read := ReadSecret
	if keyID == config.MainSigningKeyID {
		read = readMainSecret
	}
	return SigningKeyHalf(app, keyID, false, read)
}

// SigningKeyHalf returns the PEM of one half of a signing key of the app, the
// main one or an additional one, in every keys mode.
func SigningKeyHalf(app config.AppConfig, keyID string, public bool, read secretReader) (string, error) {
	key, ok := app.SigningKey(keyID)
	if !ok {
		return "", ErrUnknownSigningKey
	}
	half := key.Keys.Half(public)
	var pem string
	var err error
	switch key.Keys.Mode {
	case config.KeysModeLocal:
		pem = readPEMFile(half)
	case config.KeysModeEnvironment:
		pem = decodeB64(half)
	case config.KeysModeDatabase:
		pem, err = unseal(half, keyAAD(app.Id, keyID, public))
	case config.KeysModeAWSSM, config.KeysModeGCPSM:
		pem, err = read(key.Keys.Mode, half)
	}
	if err == nil && pem == "" {
		err = errors.New("could not load the app signing key")
	}
	return pem, err
}

// SealKeyPair seals a key pair the way mode=database stores it.
func SealKeyPair(appID, keyID, publicKey, privateKey string) (config.KeysConfig, error) {
	master := []byte(ReadDBKeysMasterKey())
	public, err := crypto.SealAESGCM([]byte(publicKey), master, keyAAD(appID, keyID, true))
	if err != nil {
		return config.KeysConfig{}, err
	}
	private, err := crypto.SealAESGCM([]byte(privateKey), master, keyAAD(appID, keyID, false))
	if err != nil {
		return config.KeysConfig{}, err
	}
	return config.NewKeysConfig(config.KeysModeDatabase, public, private), nil
}

func unseal(sealed string, aad []byte) (string, error) {
	pem, err := crypto.UnsealAESGCM(sealed, []byte(ReadDBKeysMasterKey()), aad)
	return string(pem), err
}

// keyAAD is AppKeyAAD for one key of the app. The main key keeps the value it
// had when an app had a single key. The other IDs are server-issued UUIDs.
func keyAAD(appID, keyID string, public bool) []byte {
	if keyID != config.MainSigningKeyID {
		appID += "|" + keyID
	}
	return AppKeyAAD(appID, public)
}

// readMainSecret reads a secret of the main key as before an app could have
// several: aws.FetchSecret exits the process when a first read is refused.
func readMainSecret(mode config.KeysMode, name string) (string, error) {
	if mode == config.KeysModeAWSSM {
		return aws.FetchSecret(name), nil
	}
	return ReadSecret(mode, name)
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
