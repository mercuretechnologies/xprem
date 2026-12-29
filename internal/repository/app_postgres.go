package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
	"xprem/config"
	"xprem/internal/database"
	"xprem/internal/database/postgres/pgdb"
)

type PostgresAppRepository struct {
	engine *database.Engine
}

func NewPostgresAppRepository(engine *database.Engine) *PostgresAppRepository {
	return &PostgresAppRepository{
		engine: engine,
	}
}

type InsertAppParameters struct {
	ID                          string
	Name                        string
	KeysMode                    *string
	SealedPublicKey             *string
	SealedPrivateKey            *string
	PathPublicKey               *string
	PathPrivateKey              *string
	AwsSecretIDPublic           *string
	AwsSecretIDPrivate          *string
	GcpSecretVersionNamePublic  *string
	GcpSecretVersionNamePrivate *string
	KMSKeyAddress               *string
}

func (s *PostgresAppRepository) InsertApp(ctx context.Context, app InsertAppParameters) (string, error) {
	appID := ToPgUUID(app.ID)
	params := pgdb.InsertAppParams{
		ID:                          appID,
		Name:                        app.Name,
		KeysMode:                    app.KeysMode,
		SealedPublicKey:             app.SealedPublicKey,
		SealedPrivateKey:            app.SealedPrivateKey,
		PathPublicKey:               app.PathPublicKey,
		PathPrivateKey:              app.PathPrivateKey,
		AwsSecretIDPublic:           app.AwsSecretIDPublic,
		AwsSecretIDPrivate:          app.AwsSecretIDPrivate,
		GcpSecretVersionNamePublic:  app.GcpSecretVersionNamePublic,
		GcpSecretVersionNamePrivate: app.GcpSecretVersionNamePrivate,
		KmsKeyAddress:               app.KMSKeyAddress,
	}
	insertedAppId, err := s.engine.Queries.InsertApp(ctx, params)
	if err != nil {
		if database.IsUniqueViolation(err) {
			return "", &ErrResourceAlreadyExists{Resource: "app", Identifier: app.ID}
		}
		return "", err
	}
	return insertedAppId.String(), nil
}

func (s *PostgresAppRepository) DeleteAppByID(ctx context.Context, id string) error {
	pgAppID := ToPgUUID(id)
	commandTag, err := s.engine.Queries.DeleteAppByID(ctx, pgAppID)
	if err != nil {
		return fmt.Errorf("failed to delete app from database: %w", err)
	}
	if commandTag.RowsAffected() == 0 {
		return &ErrResourceNotFound{Resource: "app", Identifier: id}
	}
	return nil
}

func (s *PostgresAppRepository) GetApps(ctx context.Context) ([]config.AppDescriptor, error) {
	rows, err := s.engine.Queries.GetApps(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve apps from database: %w", err)
	}
	apps := make([]config.AppDescriptor, len(rows))
	for i, row := range rows {
		apps[i] = config.AppDescriptor{
			Id:   row.ID.String(),
			Name: row.Name,
		}
	}
	return apps, nil
}

func (s *PostgresAppRepository) UpdateAppNameByID(ctx context.Context, id string, newName string) error {
	pgAppID := ToPgUUID(id)
	commandTag, err := s.engine.Queries.UpdateAppNameByID(ctx, pgdb.UpdateAppNameByIDParams{
		Name: newName,
		ID:   pgAppID,
	})
	if err != nil {
		return fmt.Errorf("failed to update app name in database: %w", err)
	}
	if commandTag.RowsAffected() == 0 {
		return &ErrResourceNotFound{Resource: "app", Identifier: id}
	}
	return nil
}

func (s *PostgresAppRepository) UpdateAppGitURLByID(ctx context.Context, id string, gitURL string) error {
	pgAppID := ToPgUUID(id)
	commandTag, err := s.engine.Queries.UpdateAppGitURLByID(ctx, pgdb.UpdateAppGitURLByIDParams{
		GitUrl: gitURL,
		ID:     pgAppID,
	})
	if err != nil {
		return fmt.Errorf("failed to update app git URL in database: %w", err)
	}
	if commandTag.RowsAffected() == 0 {
		return &ErrResourceNotFound{Resource: "app", Identifier: id}
	}
	return nil
}

func safeStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (s *PostgresAppRepository) AddSigningKey(ctx context.Context, appID, keyID string, pair config.SigningKey) error {
	data, err := json.Marshal(pair)
	if err != nil {
		return err
	}
	n, err := s.engine.Queries.AddAppSigningKey(ctx, pgdb.AddAppSigningKeyParams{
		AppID: ToPgUUID(appID), KeyID: keyID, KeyPair: data, MaxKeys: config.MaxSigningKeys,
	})
	if err == nil && n == 0 {
		return ErrSigningKeysChanged
	}
	return err
}

func (s *PostgresAppRepository) RetireSigningKey(ctx context.Context, appID, keyID, otherKeyID string) error {
	n, err := s.engine.Queries.RetireAppSigningKey(ctx, pgdb.RetireAppSigningKeyParams{
		AppID: ToPgUUID(appID), KeyID: keyID, OtherKeyID: otherKeyID,
	})
	if err == nil && n == 0 {
		return ErrSigningKeysChanged
	}
	return err
}

func (s *PostgresAppRepository) GetAppByID(ctx context.Context, id string) (config.AppConfig, error) {
	pgAppID := ToPgUUID(id)
	row, err := s.engine.Queries.GetAppByID(ctx, pgAppID)
	if err != nil {
		return config.AppConfig{}, fmt.Errorf("failed to retrieve app from database: %w", err)
	}
	return config.AppConfig{
		Id:     row.ID.String(),
		Name:   row.Name,
		GitURL: safeStr(row.GitUrl),
		Keys: config.KeysConfig{
			Mode: func() config.KeysMode {
				if row.KeysMode != nil {
					return config.KeysMode(*row.KeysMode)
				}
				return "" // or your default fallback string mode
			}(),
			SealedPublicKey:          safeStr(row.SealedPublicKey),
			SealedPrivateKey:         safeStr(row.SealedPrivateKey),
			PublicPath:               safeStr(row.PathPublicKey),
			PrivatePath:              safeStr(row.PathPrivateKey),
			PublicSecretId:           safeStr(row.AwsSecretIDPublic),
			PrivateSecretId:          safeStr(row.AwsSecretIDPrivate),
			PublicSecretVersionName:  safeStr(row.GcpSecretVersionNamePublic),
			PrivateSecretVersionName: safeStr(row.GcpSecretVersionNamePrivate),
			KMSKeyAddress:            safeStr(row.KmsKeyAddress),
		},
		CreatedAt:             time.Duration(row.CreatedAt.Time.UnixMilli()),
		AdditionalSigningKeys: row.AdditionalSigningKeys,
	}, nil
}
