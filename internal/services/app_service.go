package services

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/big"
	"time"
	"xprem/config"
	"xprem/internal/auditlog"
	"xprem/internal/crypto"
	"xprem/internal/helpers"
	"xprem/internal/keyStore"
	"xprem/internal/providers/expo"
	"xprem/internal/providers/gcp"
	"xprem/internal/repository"
	"xprem/internal/validation"

	"github.com/google/uuid"
)

type AppService struct {
	appRepo AppRepository
	// onAuditEvent is the audit emission seam; nil (community) means app
	// changes leave no events.
	onAuditEvent auditlog.RecordFunc
}

type AppRepository interface {
	SigningKeyWriter
	InsertApp(ctx context.Context, app repository.InsertAppParameters) (string, error)
	DeleteAppByID(ctx context.Context, id string) error
	GetApps(ctx context.Context) ([]config.AppDescriptor, error)
	UpdateAppNameByID(ctx context.Context, id string, newName string) error
	UpdateAppGitURLByID(ctx context.Context, id string, gitURL string) error
	GetAppByID(ctx context.Context, id string) (config.AppConfig, error)
}

func NewAppService(appRepo AppRepository) *AppService {
	return &AppService{
		appRepo: appRepo,
	}
}

// SetOnAuditEvent plugs the audit emission seam (see SetSSOEnforced for the
// pattern). Nil-safe.
func (s *AppService) SetOnAuditEvent(record auditlog.RecordFunc) {
	s.onAuditEvent = record
}

func (s *AppService) CreateApp(ctx context.Context, displayName string, keysConfig config.KeysConfig) (string, error) {
	return s.createApp(ctx, uuid.New(), displayName, keysConfig)
}

// Insert rejects a colliding id.
func (s *AppService) CreateAppWithId(ctx context.Context, appId uuid.UUID, displayName string, keysConfig config.KeysConfig) (string, error) {
	return s.createApp(ctx, appId, displayName, keysConfig)
}

func (s *AppService) createApp(ctx context.Context, appId uuid.UUID, displayName string, keysConfig config.KeysConfig) (string, error) {
	if err := validation.DisplayName("name", displayName); err != nil {
		return "", err
	}
	// Apps are only ever created through the control plane, the bucket repository
	// rejects InsertApp, so creation always happens at runtime, from the
	// dashboard, which offers database, aws-secrets-manager and
	// gcp-secret-manager. Neither legacy mode can carry usable key material
	// for a new app: local key paths would have to already exist on every
	// replica and cannot be provisioned from the UI, and the apps table has no
	// column for an inline b64 key, so an environment-mode app would persist
	// nothing and fail at its first manifest signature, unrepairably, since
	// UpdateApp only renames. Reject both up front rather than let them fall
	// through to a 201 and a broken app.
	//
	// This deliberately lives here and not in config.ValidateKeys: the infra->DB
	// migration loads the legacy flat-env app (which may legitimately use local
	// key files or env b64 keys) through that validator and must keep working -
	// it seals such keys into mode=database instead.
	if keysConfig.Mode == config.KeysModeLocal || keysConfig.Mode == config.KeysModeEnvironment {
		return "", validation.Errorf("keysConfig.mode",
			"%q is not supported when creating an app: it cannot be provisioned from the dashboard, use %q, %q or %q",
			keysConfig.Mode, config.KeysModeDatabase, config.KeysModeAWSSM, config.KeysModeGCPSM)
	}
	if err := config.ValidateKeys(&keysConfig, "keysConfig"); err != nil {
		// Surface as a validation error so the handler answers 400, not 500.
		return "", validation.Errorf("keysConfig", "%v", err)
	}
	modeStr := string(keysConfig.Mode)
	params := repository.InsertAppParameters{
		ID:       appId.String(),
		Name:     displayName,
		KeysMode: &modeStr,
	}
	switch keysConfig.Mode {
	case config.KeysModeDatabase:
		masterKeyStr := keyStore.ReadDBKeysMasterKey()
		if masterKeyStr == "" {
			return "", fmt.Errorf("master key is required for database keys mode")
		}
		masterKeyBytes := []byte(masterKeyStr)
		if masterKeyBytes == nil {
			return "", fmt.Errorf("invalid base64 configuration for master key")
		}
		if len(masterKeyBytes) != 32 {
			return "", fmt.Errorf("decoded master key must be exactly 32 bytes (got %d)", len(masterKeyBytes))
		}
		pubPEM, privPEM, err := crypto.GenerateRSAKeyPair()
		if err != nil {
			return "", fmt.Errorf("failed to generate application signing keys: %w", err)
		}
		// Sealed under this app id, which is also the id the row is inserted
		// with, so the binding is checked at unseal against the row the blob
		// was actually read from. See keyStore.AppKeyAAD.
		sealedPublicKey, err := crypto.SealAESGCM([]byte(pubPEM), masterKeyBytes, keyStore.AppKeyAAD(appId.String(), true))
		if err != nil {
			return "", fmt.Errorf("failed to seal public key: %w", err)
		}
		sealedPrivateKey, err := crypto.SealAESGCM([]byte(privPEM), masterKeyBytes, keyStore.AppKeyAAD(appId.String(), false))
		if err != nil {
			return "", fmt.Errorf("failed to seal private key: %w", err)
		}
		params.SealedPublicKey = &sealedPublicKey
		params.SealedPrivateKey = &sealedPrivateKey

	case config.KeysModeAWSSM:
		params.AwsSecretIDPublic = &keysConfig.PublicSecretId
		params.AwsSecretIDPrivate = &keysConfig.PrivateSecretId

	case config.KeysModeGCPSM:
		// The keys can't be changed after creation, so an unreadable secret
		// or two secrets that are not one key pair would leave an app that
		// fails every signature for good. Both are read from Secret Manager
		// now: a value read earlier, which another app on the same secret may
		// still be using, proves nothing.
		publicKey, err := gcp.FetchFreshSecret(keysConfig.PublicSecretVersionName)
		if err != nil || publicKey == "" {
			return "", validation.Errorf("keysConfig.publicSecretVersionName",
				"secret %q could not be read: check the name and that the server can access it", keysConfig.PublicSecretVersionName)
		}
		privateKey, err := gcp.FetchFreshSecret(keysConfig.PrivateSecretVersionName)
		if err != nil || privateKey == "" {
			return "", validation.Errorf("keysConfig.privateSecretVersionName",
				"secret %q could not be read: check the name and that the server can access it", keysConfig.PrivateSecretVersionName)
		}
		if err := checkSecretKeyPair(keysConfig, publicKey, privateKey); err != nil {
			return "", err
		}
		params.GcpSecretVersionNamePublic = &keysConfig.PublicSecretVersionName
		params.GcpSecretVersionNamePrivate = &keysConfig.PrivateSecretVersionName

	default:
		return "", fmt.Errorf("invalid keys mode %q", keysConfig.Mode)
	}

	insertedAppId, err := s.appRepo.InsertApp(ctx, params)
	if err != nil {
		return "", fmt.Errorf("failed to save app record to database: %w", err)
	}
	recordManagementEvent(ctx, s.onAuditEvent, auditlog.Event{
		Action:        auditlog.ActionAppCreated,
		TargetType:    "app",
		TargetID:      insertedAppId,
		TargetDisplay: displayName,
		AppID:         insertedAppId,
		Metadata:      map[string]any{"keys_mode": modeStr},
	})
	return insertedAppId, nil
}

// checkSecretKeyPair refuses two readable secrets that are not one RSA key
// pair: swapped fields, a value that is not a PEM key, or two unrelated keys.
// Such an app would be created, then fail its signatures or hand out a
// certificate that verifies none of them.
func checkSecretKeyPair(keysConfig config.KeysConfig, publicKeyPEM, privateKeyPEM string) error {
	publicKey, err := crypto.ParseRSAPublicKeyPEM(publicKeyPEM)
	if err != nil {
		return validation.Errorf("keysConfig.publicSecretVersionName",
			"secret %q is not a PEM-encoded RSA public key", keysConfig.PublicSecretVersionName)
	}
	privateKey, err := crypto.ParseRSAPrivateKeyPEM(privateKeyPEM)
	if err != nil {
		return validation.Errorf("keysConfig.privateSecretVersionName",
			"secret %q is not a PEM-encoded RSA private key", keysConfig.PrivateSecretVersionName)
	}
	if !privateKey.PublicKey.Equal(publicKey) {
		return validation.Errorf("keysConfig", "the public key in secret %q does not match the private key in secret %q",
			keysConfig.PublicSecretVersionName, keysConfig.PrivateSecretVersionName)
	}
	return nil
}

func (s *AppService) DeleteApp(ctx context.Context, app config.AppConfig) error {
	if err := s.appRepo.DeleteAppByID(ctx, app.Id); err != nil {
		return err
	}
	displayName := app.Name
	if displayName == "" {
		displayName = app.Id
	}
	recordManagementEvent(ctx, s.onAuditEvent, auditlog.Event{
		Action:        auditlog.ActionAppDeleted,
		TargetType:    "app",
		TargetID:      app.Id,
		TargetDisplay: displayName,
		AppID:         app.Id,
	})
	return nil
}

func (s *AppService) GetApps(ctx context.Context) ([]config.AppDescriptor, error) {
	return s.appRepo.GetApps(ctx)
}

func (s *AppService) GetAppByID(ctx context.Context, appId string) (config.AppConfig, error) {
	app, err := s.appRepo.GetAppByID(ctx, appId)
	if err != nil {
		return config.AppConfig{}, err
	}
	return s.PresentApp(ctx, app), nil
}

// PresentApp is the dashboard view of an app: secrets stripped, key paths
// masked, display name resolved.
func (s *AppService) PresentApp(ctx context.Context, app config.AppConfig) config.AppConfig {
	app.AccessToken = ""
	app.Keys.SealedPrivateKey = ""
	app.Keys.SealedPublicKey = ""
	app.Keys.PrivateB64 = ""
	app.Keys.PublicB64 = ""
	// In database mode an additional key is its sealed key pair, so none goes
	// out. In the secret manager modes it is only the names of two secrets,
	// which the dashboard shows.
	if app.Keys.Mode == config.KeysModeDatabase {
		app.AdditionalSigningKeys = nil
	}
	if app.Keys.Mode == config.KeysModeLocal {
		app.Keys.PrivatePath = helpers.MaskKeyPath(app.Keys.PrivatePath)
		app.Keys.PublicPath = helpers.MaskKeyPath(app.Keys.PublicPath)
	}
	if app.Name == "" {
		// The stateless flat env carries no display name, resolve it from
		// Expo for the dashboard. Best-effort and cached; "" keeps the
		// id-as-label fallback. Lives here rather than in the repository so the
		// device-facing OTA path never pays the Expo round-trip.
		app.Name = expo.FetchAppName(ctx, app.Id)
	}
	return app
}

func (s *AppService) UpdateAppName(ctx context.Context, app config.AppConfig, newName string) error {
	if err := validation.DisplayName("name", newName); err != nil {
		return err
	}
	if err := s.appRepo.UpdateAppNameByID(ctx, app.Id, newName); err != nil {
		return err
	}
	// An idempotent rename is not a change: no event.
	if app.Name == newName {
		return nil
	}
	recordManagementEvent(ctx, s.onAuditEvent, auditlog.Event{
		Action:        auditlog.ActionAppRenamed,
		TargetType:    "app",
		TargetID:      app.Id,
		TargetDisplay: newName,
		AppID:         app.Id,
		Metadata:      map[string]any{"name": newName, "previous_name": app.Name},
	})
	return nil
}

func (s *AppService) UpdateAppGitURL(ctx context.Context, app config.AppConfig, gitURL string) error {
	normalized, err := validation.GitURL("gitUrl", gitURL)
	if err != nil {
		return err
	}
	if app.GitURL == normalized {
		return nil
	}
	if err := s.appRepo.UpdateAppGitURLByID(ctx, app.Id, normalized); err != nil {
		return err
	}
	displayName := app.Name
	if displayName == "" {
		displayName = app.Id
	}
	recordManagementEvent(ctx, s.onAuditEvent, auditlog.Event{
		Action:        auditlog.ActionAppGitURLUpdated,
		TargetType:    "app",
		TargetID:      app.Id,
		TargetDisplay: displayName,
		AppID:         app.Id,
		Metadata: map[string]any{
			"git_url":          normalized,
			"previous_git_url": app.GitURL,
		},
	})
	return nil
}

func (s *AppService) RetrieveAppCertificate(ctx context.Context, appId, keyID string) (string, error) {
	app, err := s.appRepo.GetAppByID(ctx, appId)
	if err != nil {
		return "", err
	}
	return s.CertificateFor(ctx, app, keyID)
}

// CertificateFor wraps the app's public key in a self-signed code-signing
// certificate.
func (s *AppService) CertificateFor(ctx context.Context, app config.AppConfig, keyID string) (string, error) {
	if keyID == "" {
		keyID = config.MainSigningKeyID
	}
	if !app.Keys.Mode.SupportsAdditionalSigningKeys() {
		return "", validation.Errorf("keys.mode", "certificate download requires database, aws-secrets-manager or gcp-secret-manager keys")
	}
	// A stateless app has no creation date to start a certificate from.
	if app.Keys.Mode == config.KeysModeAWSSM && !config.IsDBMode() {
		return "", validation.Errorf("keys.mode", "certificate download requires the database control plane")
	}
	if !app.HasSigningKey(keyID) {
		return "", keyStore.ErrUnknownSigningKey
	}
	certificate, err := certificateOf(app, keyID)
	if err != nil {
		return "", err
	}
	// The one read we audit: key material access, behind its own permission.
	recordManagementEvent(ctx, s.onAuditEvent, auditlog.Event{
		Action:        auditlog.ActionCertificateDownloaded,
		TargetType:    "app",
		TargetID:      app.Id,
		TargetDisplay: app.Name,
		AppID:         app.Id,
		Metadata:      map[string]any{"key_id": keyID},
	})
	return certificate, nil
}

// certificateOf builds the certificate from the key pair on each call. Its
// dates come from the creation of the app for the main key, and of the key for
// an additional one, so each call gives the same certificate.
func certificateOf(app config.AppConfig, keyID string) (string, error) {
	createdAt := int64(app.CreatedAt)
	if keyID != config.MainSigningKeyID {
		createdAt = app.AdditionalSigningKeys[keyID].CreatedAt
	}
	public, private, err := keyPairOf(app, keyID)
	if err != nil {
		return "", err
	}
	return signingCertificate(public, private, app.Name, time.UnixMilli(createdAt))
}

func keyPairOf(app config.AppConfig, keyID string) (public, private string, err error) {
	isMain := keyID == config.MainSigningKeyID
	if app.Keys.Mode == config.KeysModeDatabase {
		if isMain {
			return keyStore.MainPublicKey(app), keyStore.MainPrivateKey(app), nil
		}
		if public, err = keyStore.AdditionalPublicKey(app, keyID); err != nil {
			return "", "", err
		}
		private, err = keyStore.PrivateSigningKey(app, keyID)
		return public, private, err
	}
	// Not MainPublicKey: an unreadable aws-secrets-manager key exits there.
	read := keyStore.ReadSecret
	if !isMain {
		// A certificate goes into a build: memory may hold a value from
		// before the secrets of this key were corrected.
		read = keyStore.ReadFreshSecret
	}
	publicSecret, privateSecret := keyStore.SecretNames(app, keyID)
	if public, err = read(app.Keys.Mode, publicSecret); err != nil {
		return "", "", err
	}
	private, err = read(app.Keys.Mode, privateSecret)
	return public, private, err
}

func signingCertificate(publicKey, privateKey, name string, createdAt time.Time) (string, error) {
	hash := sha256.Sum256([]byte(publicKey))
	serial := new(big.Int).SetBytes(hash[:8])
	return crypto.GenerateSelfSignedCodeSigningCertificateFromPEM(publicKey, privateKey, name, serial, createdAt.UTC().Add(-time.Hour))
}
