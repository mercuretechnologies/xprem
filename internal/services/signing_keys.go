package services

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"xprem/config"
	"xprem/internal/auditlog"
	"xprem/internal/crypto"
	"xprem/internal/keyStore"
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
	id := uuid.NewString()
	public, private, err := crypto.GenerateRSAKeyPair()
	if err != nil {
		return "", err
	}
	cert, err := signingCertificate(public, private, app.Name, time.Now())
	if err != nil {
		return "", err
	}
	pair, err := keyStore.SealAdditionalKey(app.Id, id, cert, private)
	if err != nil {
		return "", err
	}
	if err := s.appRepo.AddSigningKey(ctx, app.Id, id, pair); err != nil {
		return "", err
	}
	s.signingKeyChanged(ctx, app, id, auditlog.ActionSigningKeyGenerated)
	return id, nil
}

func (s *AppService) AddSigningKey(ctx context.Context, app config.AppConfig, publicSecret, privateSecret string) (string, error) {
	if len(SigningKeyIDs(app)) >= config.MaxSigningKeys {
		return "", validation.Errorf("signingKeys", "an app can have at most %d signing keys: retire one first", config.MaxSigningKeys)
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
		PublicSecret:  strings.TrimSpace(publicSecret),
		PrivateSecret: strings.TrimSpace(privateSecret),
		CreatedAt:     time.Now().UnixMilli(),
	}
	if err := checkSecretSigningKey(app, key); err != nil {
		return "", err
	}
	id := uuid.NewString()
	if err := s.appRepo.AddSigningKey(ctx, app.Id, id, key); err != nil {
		return "", err
	}
	s.signingKeyChanged(ctx, app, id, auditlog.ActionSigningKeyAdded)
	return id, nil
}

func checkSecretSigningKey(app config.AppConfig, key config.SigningKey) error {
	public, err := readNewKeySecret(app.Keys.Mode, "publicSecret", key.PublicSecret)
	if err != nil {
		return err
	}
	private, err := readNewKeySecret(app.Keys.Mode, "privateSecret", key.PrivateSecret)
	if err != nil {
		return err
	}
	publicKey, err := crypto.ParseRSAPublicKeyPEM(public)
	if err != nil {
		return validation.Errorf("publicSecret", "secret %q is not a PEM-encoded RSA public key", key.PublicSecret)
	}
	privateKey, err := crypto.ParseRSAPrivateKeyPEM(private)
	if err != nil {
		return validation.Errorf("privateSecret", "secret %q is not a PEM-encoded RSA private key", key.PrivateSecret)
	}
	if !privateKey.PublicKey.Equal(publicKey) {
		return validation.Errorf("publicSecret", "the public key in secret %q does not match the private key in secret %q",
			key.PublicSecret, key.PrivateSecret)
	}
	// A pair can parse and match, and still be one Go refuses to sign with.
	if _, err := signingCertificate(public, private, app.Name, time.UnixMilli(key.CreatedAt)); err != nil {
		return validation.Errorf("privateSecret", "the key in secret %q cannot sign: %v", key.PrivateSecret, err)
	}
	for _, id := range SigningKeyIDs(app) {
		// Compared by the half that signs. A key whose private half cannot be
		// read signs nothing, and is not compared.
		_, privateSecret := keyStore.SecretNames(app, id)
		known, err := keyStore.ReadSecret(app.Keys.Mode, privateSecret)
		if err != nil {
			continue
		}
		if knownKey, err := crypto.ParseRSAPrivateKeyPEM(known); err == nil && knownKey.PublicKey.Equal(publicKey) {
			return validation.Errorf("publicSecret", "this key pair is already signing key %q of the app", id)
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

func canSign(app config.AppConfig, keyID string) bool {
	var private string
	var err error
	if app.Keys.Mode == config.KeysModeDatabase {
		// PrivateSigningKey exits when the first read of the master key fails.
		if secretID := config.GetEnv("AWSSM_DB_KEYS_MASTER_KEY_SECRET_ID"); secretID != "" {
			if _, err := keyStore.ReadSecret(config.KeysModeAWSSM, secretID); err != nil {
				return false
			}
		}
		private, err = keyStore.PrivateSigningKey(app, keyID)
	} else {
		// Not from the memo: the secret may be gone since.
		_, privateSecret := keyStore.SecretNames(app, keyID)
		private, err = keyStore.ReadFreshSecret(app.Keys.Mode, privateSecret)
	}
	if err != nil {
		return false
	}
	_, err = crypto.SignRSASHA256("", private)
	return err == nil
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
		working := slices.IndexFunc(others, func(id string) bool { return canSign(app, id) })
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
