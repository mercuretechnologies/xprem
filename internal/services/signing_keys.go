package services

import (
	"context"
	"maps"
	"slices"
	"time"
	"xprem/config"
	"xprem/internal/auditlog"
	"xprem/internal/cache"
	"xprem/internal/crypto"
	"xprem/internal/keyStore"
	"xprem/internal/validation"

	"github.com/google/uuid"
)

type SigningKeyWriter interface {
	AddSigningKey(ctx context.Context, appID, keyID string, pair config.SigningKey) error
	RetireSigningKey(ctx context.Context, appID, keyID string) error
}

func SigningKeyIDs(app config.AppConfig) []string {
	ids := slices.Sorted(maps.Keys(app.AdditionalSigningKeys))
	if app.HasSigningKey(config.MainSigningKeyID) {
		ids = append([]string{config.MainSigningKeyID}, ids...)
	}
	return ids
}

func (s *AppService) GenerateSigningKey(ctx context.Context, app config.AppConfig) (string, error) {
	if app.Keys.Mode != config.KeysModeDatabase {
		return "", validation.Errorf("keys.mode", "only database-managed signing keys can be generated here")
	}
	id := uuid.NewString()
	public, private, err := crypto.GenerateRSAKeyPair()
	if err != nil {
		return "", err
	}
	cert, err := signingCertificate(public, private, app.Name, time.Now())
	if err != nil {
		return "", err
	}
	pair, err := keyStore.SealSigningKey(app.Id, id, cert, private)
	if err != nil {
		return "", err
	}
	if err := s.appRepo.AddSigningKey(ctx, app.Id, id, pair); err != nil {
		return "", err
	}
	s.signingKeyChanged(ctx, app, id, auditlog.ActionSigningKeyGenerated)
	return id, nil
}

func (s *AppService) RetireSigningKey(ctx context.Context, app config.AppConfig, keyID string) error {
	if app.Keys.Mode != config.KeysModeDatabase {
		return validation.Errorf("keys.mode", "only database-managed signing keys can be retired here")
	}
	if !app.HasSigningKey(keyID) {
		return keyStore.ErrUnknownSigningKey
	}
	if err := s.appRepo.RetireSigningKey(ctx, app.Id, keyID); err != nil {
		return err
	}
	s.signingKeyChanged(ctx, app, keyID, auditlog.ActionSigningKeyRetired)
	return nil
}

func (s *AppService) signingKeyChanged(ctx context.Context, app config.AppConfig, keyID string, action auditlog.Action) {
	cache.GetCache().Delete(appConfigCacheKey(app.Id))
	recordManagementEvent(ctx, s.onAuditEvent, auditlog.Event{
		Action:        action,
		TargetType:    "app",
		TargetID:      app.Id,
		TargetDisplay: app.Name,
		AppID:         app.Id,
		Metadata:      map[string]any{"key_id": keyID},
	})
}
