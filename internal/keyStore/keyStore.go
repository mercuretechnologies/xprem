package keyStore

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"xprem/config"
	"xprem/internal/crypto"
	"xprem/internal/providers/aws"
	"xprem/internal/providers/gcp"
)

// GetPublicExpoKey returns the PEM-encoded Expo public signing key for the
// given app, resolving it from the app's KeysConfig (local file, AWS or Google
// Secret Manager, inline b64, or the database). Returns "" on any read failure, callers that need
// to differentiate "not configured" from "read error" should use
// ReadExpoKey with the "public" selector.
func GetPublicExpoKey(app config.AppConfig) string {
	return readExpoKey(app, true)
}

// GetPrivateExpoKey mirrors GetPublicExpoKey for the private half.
func GetPrivateExpoKey(app config.AppConfig) string {
	return readExpoKey(app, false)
}

var ErrUnknownSigningKey = errors.New("unknown or retired signing key")

func PrivateSigningKey(app config.AppConfig, keyID string) (string, error) {
	if !app.HasSigningKey(keyID) {
		return "", ErrUnknownSigningKey
	}
	if keyID == config.MainSigningKeyID {
		private := GetPrivateExpoKey(app)
		if private == "" {
			return "", errors.New("could not load the app signing key")
		}
		return private, nil
	}
	if app.Keys.Mode == config.KeysModeDatabase {
		return openRotatedKey(app, keyID, false)
	}
	return ReadSecret(app.Keys.Mode, app.AdditionalSigningKeys[keyID].PrivateSecret, false)
}

func RotatedCertificate(app config.AppConfig, keyID string) (string, error) {
	return openRotatedKey(app, keyID, true)
}

func SecretKeyPair(app config.AppConfig, keyID string) (public, private string, err error) {
	publicName, privateName := SecretNames(app, keyID)
	// The memo may predate a rotated key. The main key keeps it: a failed fresh
	// read forgets the value, and aws.FetchSecret then exits.
	fresh := keyID != config.MainSigningKeyID
	if public, err = ReadSecret(app.Keys.Mode, publicName, fresh); err != nil {
		return "", "", err
	}
	private, err = ReadSecret(app.Keys.Mode, privateName, fresh)
	return public, private, err
}

func SecretNames(app config.AppConfig, keyID string) (public, private string) {
	switch {
	case keyID != config.MainSigningKeyID:
		key := app.AdditionalSigningKeys[keyID]
		return key.PublicSecret, key.PrivateSecret
	case app.Keys.Mode == config.KeysModeAWSSM:
		return app.Keys.PublicSecretId, app.Keys.PrivateSecretId
	}
	return app.Keys.PublicSecretVersionName, app.Keys.PrivateSecretVersionName
}

// ReadSecret never exits the process, unlike aws.FetchSecret: a rotated key
// that became unreadable must only fail the requests that ask for it. fresh
// skips the memo.
func ReadSecret(mode config.KeysMode, name string, fresh bool) (string, error) {
	var value string
	var err error
	switch {
	case mode == config.KeysModeAWSSM && fresh:
		value, err = aws.FetchFreshSecret(name)
	case mode == config.KeysModeAWSSM:
		value, err = aws.ReadSecret(name)
	case mode == config.KeysModeGCPSM && fresh:
		value, err = gcp.FetchFreshSecret(name)
	case mode == config.KeysModeGCPSM:
		value = gcp.FetchSecret(name)
	}
	if err != nil || value == "" {
		return "", fmt.Errorf("secret %q could not be read", name)
	}
	return value, nil
}

func openRotatedKey(app config.AppConfig, keyID string, public bool) (string, error) {
	key := app.AdditionalSigningKeys[keyID]
	sealed := key.SealedPrivateKey
	if public {
		sealed = key.SealedCertificate
	}
	pem, err := crypto.UnsealAESGCM(sealed, []byte(ReadDBKeysMasterKey()), rotatedKeyAAD(app.Id, keyID, public))
	return string(pem), err
}

// Rotated keys have distinct AAD even within the same app. Both IDs are
// server-issued UUIDs. The original key keeps its historical AppKeyAAD.
func rotatedKeyAAD(appID, keyID string, public bool) []byte {
	return AppKeyAAD(appID+"|"+keyID, public)
}

func SealSigningKey(appID, keyID, certificate, privateKey string) (config.SigningKey, error) {
	master := []byte(ReadDBKeysMasterKey())
	cert, err := crypto.SealAESGCM([]byte(certificate), master, rotatedKeyAAD(appID, keyID, true))
	if err != nil {
		return config.SigningKey{}, err
	}
	private, err := crypto.SealAESGCM([]byte(privateKey), master, rotatedKeyAAD(appID, keyID, false))
	if err != nil {
		return config.SigningKey{}, err
	}
	return config.SigningKey{SealedCertificate: cert, SealedPrivateKey: private}, nil
}

// AppKeyAAD binds a mode=database sealed key blob to the app id it belongs to
// and to which half of the pair it is, as AES-GCM additional authenticated data.
//
// Every app seals under the same deployment-wide master key, so without this
// binding any sealed blob decrypts cleanly from any row: a staging dump restored
// over prod, a botched migration, or a future query joining the wrong row would
// hand back a valid-looking key of the wrong app, and the mistake would only
// surface as a signature rejection on every already-installed client. Binding
// makes the unseal fail at the point of the mistake instead.
//
// The value is derived, never stored, it is rebuilt at unseal time from the
// app id of the row the blob was actually read from, which is what makes the
// check meaningful. Changing this format invalidates every existing blob.
func AppKeyAAD(appId string, public bool) []byte {
	half := "private"
	if public {
		half = "public"
	}
	return []byte(appId + "|" + half)
}

// ReadDBKeysMasterKey retrieves the 32-byte symmetric master key as a raw
// binary string. To avoid the logistical overhead and lack of native OpenSSL standard
// commands for symmetric PEM files, the secret is strictly managed as a standard 44-character Base64 text string.
// It decodes the payload at runtime into its 32 binary characters, supporting both production
// (AWS Secrets Manager) and local development (flat environment variables) workflows.
func ReadDBKeysMasterKey() string {
	if secretId := config.GetEnv("AWSSM_DB_KEYS_MASTER_KEY_SECRET_ID"); secretId != "" {
		b64Secret := aws.FetchSecret(secretId)
		if b64Secret == "" {
			return ""
		}
		return decodeB64(b64Secret)
	}
	if b64Env := config.GetEnv("DB_KEYS_MASTER_KEY_B64"); b64Env != "" {
		return decodeB64(b64Env)
	}
	return ""
}

func readExpoKey(app config.AppConfig, public bool) string {
	k := app.Keys
	switch k.Mode {
	case config.KeysModeLocal:
		if public {
			return readPEMFile(k.PublicPath)
		}
		return readPEMFile(k.PrivatePath)
	case config.KeysModeAWSSM:
		if public {
			return aws.FetchSecret(k.PublicSecretId)
		}
		return aws.FetchSecret(k.PrivateSecretId)
	case config.KeysModeEnvironment:
		if public {
			return decodeB64(k.PublicB64)
		}
		return decodeB64(k.PrivateB64)
	case config.KeysModeGCPSM:
		if public {
			return gcp.FetchSecret(k.PublicSecretVersionName)
		}
		return gcp.FetchSecret(k.PrivateSecretVersionName)
	case config.KeysModeDatabase:
		aad := AppKeyAAD(app.Id, public)
		if public {
			key, err := crypto.UnsealAESGCM(k.SealedPublicKey, []byte(ReadDBKeysMasterKey()), aad)
			if err != nil {
				log.Printf("Failed to unseal sealed public key for app %q: %v", app.Id, err)
				return ""
			}
			return string(key)
		}
		key, err := crypto.UnsealAESGCM(k.SealedPrivateKey, []byte(ReadDBKeysMasterKey()), aad)
		if err != nil {
			log.Printf("Failed to unseal sealed private key for app %q: %v", app.Id, err)
			return ""
		}
		return string(key)
	}
	return ""
}

// GetPrivateCloudfrontKey is deployment-global (one CDN per server) so it
// stays on plain env vars and is not part of the per-app config.
//
// When KEYS_STORAGE_TYPE is set it selects the CloudFront key source, the same
// way it selects the Expo key source in stateless mode:
// aws-secrets-manager → AWSSM_CLOUDFRONT_PRIVATE_KEY_SECRET_ID,
// environment → PRIVATE_CLOUDFRONT_KEY_B64, local → PRIVATE_CLOUDFRONT_KEY_PATH.
// A source set for a different mode is deliberately ignored (with a one-time
// warning) instead of silently winning over the configured mode.
//
// When KEYS_STORAGE_TYPE is unset the sources are tried in order: AWSSM,
// then B64, then PATH.
func GetPrivateCloudfrontKey() string {
	secretId := config.GetEnv("AWSSM_CLOUDFRONT_PRIVATE_KEY_SECRET_ID")
	b64 := config.GetEnv("PRIVATE_CLOUDFRONT_KEY_B64")
	path := config.GetEnv("PRIVATE_CLOUDFRONT_KEY_PATH")
	mode := config.GetEnv("KEYS_STORAGE_TYPE")
	switch mode {
	case "aws-secrets-manager":
		warnCloudfrontSourceMismatch(mode, secretId == "", b64 != "" || path != "")
		if secretId == "" {
			return ""
		}
		return aws.FetchSecret(secretId)
	case "environment":
		warnCloudfrontSourceMismatch(mode, b64 == "", secretId != "" || path != "")
		return decodeB64(b64)
	case "local":
		warnCloudfrontSourceMismatch(mode, path == "", secretId != "" || b64 != "")
		return readPEMFile(path)
	}
	if secretId != "" {
		return aws.FetchSecret(secretId)
	}
	if b64 != "" {
		return decodeB64(b64)
	}
	if path != "" {
		return readPEMFile(path)
	}
	return ""
}

var cloudfrontSourceMismatchOnce sync.Once

// warnCloudfrontSourceMismatch logs once when KEYS_STORAGE_TYPE selects an
// empty CloudFront key source while another source is set, the exact
// misconfiguration that used to be silently masked by the old
// first-source-wins behavior, and that now disables the CDN.
func warnCloudfrontSourceMismatch(mode string, selectedEmpty, otherSet bool) {
	if !selectedEmpty || !otherSet {
		return
	}
	cloudfrontSourceMismatchOnce.Do(func() {
		log.Printf("KEYS_STORAGE_TYPE=%s selects an empty CloudFront private key source while another CloudFront key variable is set; the other variable is ignored and the CloudFront CDN stays disabled", mode)
	})
}

func readPEMFile(path string) string {
	if path == "" {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		fmt.Println("Error opening key file:", err)
		return ""
	}
	defer file.Close()
	content, err := io.ReadAll(file)
	if err != nil {
		fmt.Println("Error reading key file:", err)
		return ""
	}
	return string(content)
}

func decodeB64(b64 string) string {
	if b64 == "" {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		log.Printf("Failed to decode base64 key: %v", err)
		return ""
	}
	return string(decoded)
}
