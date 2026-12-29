package services

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"xprem/config"
	"xprem/internal/auditlog"
	"xprem/internal/crypto"
	"xprem/internal/keyStore"
	"xprem/internal/kms"
	"xprem/internal/repository"
	"xprem/internal/validation"

	"github.com/google/uuid"
)

type SigningKeyWriter interface {
	AddSigningKey(ctx context.Context, appID, keyID string, pair config.SigningKey) error
	// RetireSigningKey refuses when otherKeyID is not an active key.
	RetireSigningKey(ctx context.Context, appID, keyID, otherKeyID string) error
}

func SigningKeyIDs(app config.AppConfig) []string {
	ids := slices.Sorted(maps.Keys(app.AdditionalSigningKeys))
	if app.HasSigningKey(config.MainSigningKeyID) {
		ids = append([]string{config.MainSigningKeyID}, ids...)
	}
	return ids
}

func (s *AppService) generateSigningKey(ctx context.Context, app config.AppConfig) (string, error) {
	keyID := uuid.NewString()
	publicKeyPEM, privateKeyPEM, err := crypto.GenerateRSAKeyPair()
	if err != nil {
		return "", err
	}
	sealedKeys, err := keyStore.SealKeyPair(app.Id, keyID, publicKeyPEM, privateKeyPEM)
	if err != nil {
		return "", err
	}
	signingKey := config.SigningKey{Keys: sealedKeys, CreatedAt: time.Now().UnixMilli()}
	if err := s.appRepo.AddSigningKey(ctx, app.Id, keyID, signingKey); err != nil {
		return "", err
	}
	s.signingKeyChanged(ctx, app, keyID, auditlog.ActionSigningKeyGenerated)
	return keyID, nil
}

func tooManySigningKeys() error {
	return validation.Errorf("signingKeys", "an app can have at most %d signing keys: retire one first", config.MaxSigningKeys)
}

func (s *AppService) AddSigningKey(ctx context.Context, app config.AppConfig, publicSecret, privateSecret string) (string, error) {
	if len(SigningKeyIDs(app)) >= config.MaxSigningKeys {
		return "", tooManySigningKeys()
	}
	switch app.Keys.Mode {
	case config.KeysModeDatabase:
		if publicSecret != "" || privateSecret != "" {
			return "", validation.Errorf("keys.mode", "a database app generates its signing keys: send no secret name")
		}
		return s.generateSigningKey(ctx, app)
	case config.KeysModeAWSSM, config.KeysModeGCPSM:
		if !config.IsDBMode() {
			return "", repository.ErrNotSupportedInStatelessMode
		}
	default:
		return "", validation.Errorf("keys.mode",
			"a %s app signs with the one key of its configuration: only database, aws-secrets-manager and gcp-secret-manager apps can add a signing key", app.Keys.Mode)
	}
	key := config.SigningKey{
		Keys:      config.SecretManagerKeys(app.Keys.Mode, strings.TrimSpace(publicSecret), strings.TrimSpace(privateSecret)),
		CreatedAt: time.Now().UnixMilli(),
	}
	if err := checkSecretSigningKey(app, key); err != nil {
		return "", err
	}
	return s.storeSigningKey(ctx, app, key)
}

// AddKMSSigningKey is AddSigningKey for a key-management-service app.
func (s *AppService) AddKMSSigningKey(ctx context.Context, app config.AppConfig, keyAddress string) (string, error) {
	if len(SigningKeyIDs(app)) >= config.MaxSigningKeys {
		return "", tooManySigningKeys()
	}
	keyAddress = strings.TrimSpace(keyAddress)
	createdAt := time.Now()
	if err := checkKMSKey(app, keyAddress, createdAt); err != nil {
		return "", err
	}
	return s.storeSigningKey(ctx, app, config.SigningKey{
		Keys:      config.KeysConfig{Mode: config.KeysModeKMS, KMSKeyAddress: keyAddress},
		CreatedAt: createdAt.UnixMilli(),
	})
}

func (s *AppService) storeSigningKey(ctx context.Context, app config.AppConfig, key config.SigningKey) (string, error) {
	id := uuid.NewString()
	if err := s.appRepo.AddSigningKey(ctx, app.Id, id, key); err != nil {
		return "", err
	}
	s.signingKeyChanged(ctx, app, id, auditlog.ActionSigningKeyAdded)
	return id, nil
}

// checkKMSKey accepts a key the server can read and sign with, and that is not
// a key of the app yet.
func checkKMSKey(app config.AppConfig, keyAddress string, createdAt time.Time) error {
	const field = "kmsKeyAddress"
	if err := config.ValidateKMSKeyAddress(keyAddress, field); err != nil {
		return validation.Errorf(field, "%v", err)
	}
	key, err := kms.ReadKey(keyAddress)
	if unsuitable := (*crypto.UnsuitableKeyError)(nil); errors.As(err, &unsuitable) {
		return validation.Errorf(field, "key %q cannot sign updates: %v", keyAddress, unsuitable)
	}
	if err != nil {
		log.Printf("Refused a signing key: %v", err)
		return validation.Errorf(field, "key %q could not be read: check that it exists, is enabled, is an RSA signing key, and that the server can access it", keyAddress)
	}
	if _, err := kmsKeyCertificate(key, app.Name, createdAt); err != nil {
		log.Printf("Refused a signing key: %v", err)
		return validation.Errorf(field, "key %q did not sign: check that it is enabled and that the server is allowed to sign with it", keyAddress)
	}
	for _, existingKeyID := range SigningKeyIDs(app) {
		existingSigningKey, _ := app.SigningKey(existingKeyID)
		alreadyUsed := existingSigningKey.Keys.KMSKeyAddress == keyAddress
		if !alreadyUsed {
			// The same key can have two addresses: imported twice, or replicated.
			existingKey, err := kms.ReadKey(existingSigningKey.Keys.KMSKeyAddress)
			alreadyUsed = err == nil && key.Public().(*rsa.PublicKey).Equal(existingKey.Public())
		}
		if alreadyUsed {
			return validation.Errorf(field, "this key is already signing key %q of the app", existingKeyID)
		}
	}
	return nil
}

func checkSecretSigningKey(app config.AppConfig, key config.SigningKey) error {
	publicSecretName, privateSecretName := key.Keys.PublicKeySource(), key.Keys.PrivateKeySource()
	publicKeyPEM, err := readNewKeySecret(app.Keys.Mode, "publicSecret", publicSecretName)
	if err != nil {
		return err
	}
	privateKeyPEM, err := readNewKeySecret(app.Keys.Mode, "privateSecret", privateSecretName)
	if err != nil {
		return err
	}
	publicKey, err := crypto.ParseRSAPublicKeyPEM(publicKeyPEM)
	if err != nil {
		return validation.Errorf("publicSecret", "secret %q is not a PEM-encoded RSA public key", publicSecretName)
	}
	privateKey, err := crypto.ParseRSAPrivateKeyPEM(privateKeyPEM)
	if err != nil {
		return validation.Errorf("privateSecret", "secret %q is not a PEM-encoded RSA private key", privateSecretName)
	}
	if !privateKey.PublicKey.Equal(publicKey) {
		return validation.Errorf("publicSecret", "the public key in secret %q does not match the private key in secret %q",
			publicSecretName, privateSecretName)
	}
	// A pair can parse and match, and still be one Go refuses to sign with.
	if _, err := signingCertificate(publicKeyPEM, privateKeyPEM, app.Name, time.UnixMilli(key.CreatedAt)); err != nil {
		return validation.Errorf("privateSecret", "the key in secret %q cannot sign: %v", privateSecretName, err)
	}
	for _, existingKeyID := range SigningKeyIDs(app) {
		// Compared by the private key, the one that signs. A key whose private
		// key cannot be read signs nothing, and is not compared.
		existingPrivateKeyPEM, err := keyStore.ReadPrivateKey(app, existingKeyID, keyStore.ReadSecretWithoutRecordingFailure)
		if err != nil {
			continue
		}
		existingPrivateKey, err := crypto.ParseRSAPrivateKeyPEM(existingPrivateKeyPEM)
		if err == nil && existingPrivateKey.PublicKey.Equal(publicKey) {
			return validation.Errorf("publicSecret", "this key pair is already signing key %q of the app", existingKeyID)
		}
	}
	return nil
}

// What Secrets Manager accepts in a name or an ARN. Anything else is neither
// sent to the manager nor echoed: it may be a key pasted in place of its name.
// The length is what tells a base64 key: the longest ARN stays under 600.
var awsSecretID = regexp.MustCompile(`^[A-Za-z0-9/_+=.@:-]{1,600}$`)

func readNewKeySecret(mode config.KeysMode, field, name string) (string, error) {
	if name == "" {
		return "", validation.Errorf(field, "the name of the secret that holds this half of the key is required")
	}
	if mode == config.KeysModeGCPSM && config.ValidateGCPSecretVersionName(name, field) != nil {
		return "", validation.Errorf(field, "must be a version resource name (projects/{project}/secrets/{secret}/versions/{version})")
	}
	if mode == config.KeysModeAWSSM && !awsSecretID.MatchString(name) {
		return "", validation.Errorf(field, "must be the name or the ARN of a secret")
	}
	value, err := keyStore.ReadFreshSecret(mode, name)
	if err != nil {
		return "", validation.Errorf(field, "secret %q could not be read: check the name and that the server can access it", name)
	}
	return value, nil
}

var ErrNoOtherWorkingSigningKey = errors.New("this key was not retired: no other signing key of the app can be read and can sign right now")

func hasUsableCertificate(app config.AppConfig, keyID string) bool {
	certificatePEM, err := certificateOf(app, keyID)
	if err != nil {
		return false
	}
	block, _ := pem.Decode([]byte(certificatePEM))
	certificate, err := x509.ParseCertificate(block.Bytes)
	return err == nil && time.Now().Before(certificate.NotAfter)
}

func (s *AppService) RetireSigningKey(ctx context.Context, app config.AppConfig, keyID string) error {
	if !app.Keys.Mode.SupportsAdditionalSigningKeys() {
		return validation.Errorf("keys.mode", "a %s app signs with the one key of its configuration: it has no signing key to retire", app.Keys.Mode)
	}
	if !app.HasSigningKey(keyID) {
		return keyStore.ErrUnknownSigningKey
	}
	others := slices.DeleteFunc(SigningKeyIDs(app), func(id string) bool { return id == keyID })
	otherKeyID := ""
	if len(others) > 0 {
		working := slices.IndexFunc(others, func(id string) bool { return hasUsableCertificate(app, id) })
		if working < 0 {
			return ErrNoOtherWorkingSigningKey
		}
		otherKeyID = others[working]
	}
	if err := s.appRepo.RetireSigningKey(ctx, app.Id, keyID, otherKeyID); err != nil {
		return err
	}
	s.signingKeyChanged(ctx, app, keyID, auditlog.ActionSigningKeyRetired)
	return nil
}

func (s *AppService) signingKeyChanged(ctx context.Context, app config.AppConfig, keyID string, action auditlog.Action) {
	forgetAppConfig(app.Id)
	recordManagementEvent(ctx, s.onAuditEvent, auditlog.Event{
		Action:        action,
		TargetType:    "app",
		TargetID:      app.Id,
		TargetDisplay: app.Name,
		AppID:         app.Id,
		Metadata:      map[string]any{"key_id": keyID},
	})
}
