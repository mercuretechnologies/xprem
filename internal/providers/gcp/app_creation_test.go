package gcp_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"xprem/config"
	"xprem/internal/crypto"
	"xprem/internal/providers/gcp"
	"xprem/internal/repository"
	"xprem/internal/services"
	"xprem/internal/validation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// App creation reads its two secrets through this package, and only this
// package can stand a fake Secret Manager in: hence a test of the service here.

type appRepo struct {
	services.SigningKeyWriter
	inserted int
}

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

// fakeSecrets is what a fake Secret Manager holds, by version name. Once
// failing is set, it answers every read with that status.
type fakeSecrets struct {
	mu      sync.Mutex
	values  map[string]string
	failing int
	reads   int
}

func useFakeSecrets(t *testing.T, values map[string]string) *fakeSecrets {
	t.Helper()
	secrets := &fakeSecrets{values: values}
	gcp.UseFakeSecretManager(t, func(w http.ResponseWriter, r *http.Request) {
		versionName := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/"), ":access")
		secrets.mu.Lock()
		secrets.reads++
		value, known := secrets.values[versionName]
		failing := secrets.failing
		secrets.mu.Unlock()
		switch {
		case failing != 0:
			gcp.WriteSecretManagerError(w, failing)
		case !known:
			gcp.WriteSecretManagerError(w, http.StatusNotFound)
		default:
			gcp.WriteSecretPayload(w, value)
		}
	})
	return secrets
}

func (s *fakeSecrets) set(versionName, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[versionName] = value
}

func (s *fakeSecrets) failWith(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = status
}

func (s *fakeSecrets) readCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func newKeyPair(t *testing.T) (publicKey, privateKey string) {
	t.Helper()
	publicKey, privateKey, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	return publicKey, privateKey
}

func gcpKeys(publicSecret, privateSecret string) config.KeysConfig {
	return config.KeysConfig{
		Mode:                     config.KeysModeGCPSM,
		PublicSecretVersionName:  publicSecret,
		PrivateSecretVersionName: privateSecret,
	}
}

// createAppOnKnownSecrets creates a first app on two secrets, which leaves
// their values in memory, then a second app once Secret Manager answers every
// read with status.
func createAppOnKnownSecrets(t *testing.T, status int) (repo *appRepo, publicKey, privateKey string, err error) {
	t.Helper()
	t.Setenv("DB_URL", "postgres://fake")
	publicKey, privateKey = newKeyPair(t)
	secrets := useFakeSecrets(t, map[string]string{publicVersionName: publicKey, privateVersionName: privateKey})
	repo = &appRepo{}
	appService := services.NewAppService(repo)
	keys := gcpKeys(publicVersionName, privateVersionName)
	_, err = appService.CreateApp(context.Background(), "First app", keys)
	require.NoError(t, err)
	require.Equal(t, privateKey, gcp.FetchSecret(privateVersionName))

	secrets.failWith(status)
	_, err = appService.CreateApp(context.Background(), "Second app", keys)
	return repo, publicKey, privateKey, err
}

func TestAppCreationIsRefusedWhenAKnownSecretBecameUnreadable(t *testing.T) {
	repo, _, _, err := createAppOnKnownSecrets(t, http.StatusForbidden)

	var refused *validation.Error
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "keysConfig.publicSecretVersionName", refused.Field)
	assert.Equal(t, 1, repo.inserted)
}

func TestAppCreationRefusedOnAnOutageLeavesTheOtherAppSigning(t *testing.T) {
	repo, publicKey, privateKey, err := createAppOnKnownSecrets(t, http.StatusServiceUnavailable)

	var refused *validation.Error
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, 1, repo.inserted)
	// The first app still signs with the value read before the outage.
	assert.Equal(t, privateKey, gcp.FetchSecret(privateVersionName))
	assert.Equal(t, publicKey, gcp.FetchSecret(publicVersionName))
}

func TestAppCreationAcceptsACorrectedKeyPairAtOnce(t *testing.T) {
	const (
		latestPublic  = "projects/p/secrets/xprem-public/versions/latest"
		latestPrivate = "projects/p/secrets/xprem-private/versions/latest"
	)
	t.Setenv("DB_URL", "postgres://fake")
	publicKey, privateKey := newKeyPair(t)
	otherPublicKey, _ := newKeyPair(t)
	secrets := useFakeSecrets(t, map[string]string{latestPublic: otherPublicKey, latestPrivate: privateKey})
	repo := &appRepo{}
	appService := services.NewAppService(repo)
	keys := gcpKeys(latestPublic, latestPrivate)

	_, err := appService.CreateApp(context.Background(), "My app", keys)
	var refused *validation.Error
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "keysConfig", refused.Field)
	assert.Contains(t, refused.Message, "does not match")
	require.Equal(t, 0, repo.inserted)

	// "latest" now points at the right public key: the next attempt reads it,
	// not the value it has just refused.
	secrets.set(latestPublic, publicKey)
	_, err = appService.CreateApp(context.Background(), "My app", keys)
	require.NoError(t, err)
	assert.Equal(t, 1, repo.inserted)
}

func TestAppCreationRefusedForItsKeyPairLeavesTheOtherAppSigning(t *testing.T) {
	const otherPrivateVersionName = "projects/p/secrets/other-private/versions/1"
	t.Setenv("DB_URL", "postgres://fake")
	publicKey, privateKey := newKeyPair(t)
	_, otherPrivateKey := newKeyPair(t)
	secrets := useFakeSecrets(t, map[string]string{
		publicVersionName:       publicKey,
		privateVersionName:      privateKey,
		otherPrivateVersionName: otherPrivateKey,
	})
	repo := &appRepo{}
	appService := services.NewAppService(repo)
	_, err := appService.CreateApp(context.Background(), "First app", gcpKeys(publicVersionName, privateVersionName))
	require.NoError(t, err)

	// A second app names the first one's public secret with a private key
	// that is not its pair.
	_, err = appService.CreateApp(context.Background(), "Second app", gcpKeys(publicVersionName, otherPrivateVersionName))
	var refused *validation.Error
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "keysConfig", refused.Field)
	assert.Equal(t, 1, repo.inserted)

	// The first app's keys are still in memory: it signs without a new read.
	readsAfterRefusal := secrets.readCount()
	assert.Equal(t, publicKey, gcp.FetchSecret(publicVersionName))
	assert.Equal(t, privateKey, gcp.FetchSecret(privateVersionName))
	assert.Equal(t, readsAfterRefusal, secrets.readCount())
}
