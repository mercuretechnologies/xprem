package gcp_test

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"xprem/config"
	"xprem/internal/providers/gcp"
	"xprem/internal/repository"
	"xprem/internal/services"
	"xprem/internal/validation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// App creation reads its two secrets through this package, and only this
// package can stand a fake Secret Manager in: hence a test of the service here.

type appRepo struct{ inserted int }

func (r *appRepo) InsertApp(_ context.Context, app repository.InsertAppParameters) (string, error) {
	r.inserted++
	return app.ID, nil
}
func (r *appRepo) DeleteAppByID(context.Context, string) error               { return nil }
func (r *appRepo) GetApps(context.Context) ([]config.AppDescriptor, error)   { return nil, nil }
func (r *appRepo) UpdateAppNameByID(context.Context, string, string) error   { return nil }
func (r *appRepo) UpdateAppGitURLByID(context.Context, string, string) error { return nil }
func (r *appRepo) GetAppByID(context.Context, string) (config.AppConfig, error) {
	return config.AppConfig{}, nil
}

const (
	publicVersionName  = "projects/p/secrets/xprem-public/versions/1"
	privateVersionName = "projects/p/secrets/xprem-private/versions/1"
)

// createAppOnKnownSecrets creates a first app on two secrets, which leaves
// their values in memory, then a second app once Secret Manager answers every
// read with status.
func createAppOnKnownSecrets(t *testing.T, status int) (*appRepo, error) {
	t.Helper()
	t.Setenv("DB_URL", "postgres://fake")
	var failing atomic.Bool
	gcp.UseFakeSecretManager(t, func(w http.ResponseWriter, _ *http.Request) {
		if failing.Load() {
			gcp.WriteSecretManagerError(w, status)
			return
		}
		gcp.WriteSecretPayload(w, "key")
	})
	repo := &appRepo{}
	appService := services.NewAppService(repo)
	keys := config.KeysConfig{
		Mode:                     config.KeysModeGCPSM,
		PublicSecretVersionName:  publicVersionName,
		PrivateSecretVersionName: privateVersionName,
	}
	_, err := appService.CreateApp(context.Background(), "First app", keys)
	require.NoError(t, err)
	require.Equal(t, "key", gcp.FetchSecret(privateVersionName))

	failing.Store(true)
	_, err = appService.CreateApp(context.Background(), "Second app", keys)
	return repo, err
}

func TestAppCreationIsRefusedWhenAKnownSecretBecameUnreadable(t *testing.T) {
	repo, err := createAppOnKnownSecrets(t, http.StatusForbidden)

	var refused *validation.Error
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "keysConfig.publicSecretVersionName", refused.Field)
	assert.Equal(t, 1, repo.inserted)
}

func TestAppCreationRefusedOnAnOutageLeavesTheOtherAppSigning(t *testing.T) {
	repo, err := createAppOnKnownSecrets(t, http.StatusServiceUnavailable)

	var refused *validation.Error
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, 1, repo.inserted)
	// The first app still signs with the value read before the outage.
	assert.Equal(t, "key", gcp.FetchSecret(privateVersionName))
	assert.Equal(t, "key", gcp.FetchSecret(publicVersionName))
}
