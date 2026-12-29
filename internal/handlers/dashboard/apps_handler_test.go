package handlers

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"xprem/config"
	cache2 "xprem/internal/cache"
	"xprem/internal/crypto"
	"xprem/internal/dashboard"
	"xprem/internal/keyStore"
	"xprem/internal/repository"
	"xprem/internal/services"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"
)

// fakeAppRepo serves a fixed app list; only GetApps matters here.
type fakeAppRepo struct {
	services.SigningKeyWriter
	apps []config.AppDescriptor
}

func (f *fakeAppRepo) InsertApp(_ context.Context, _ repository.InsertAppParameters) (string, error) {
	panic("unused")
}
func (f *fakeAppRepo) DeleteAppByID(_ context.Context, _ string) error { panic("unused") }
func (f *fakeAppRepo) GetApps(_ context.Context) ([]config.AppDescriptor, error) {
	return f.apps, nil
}
func (f *fakeAppRepo) UpdateAppNameByID(_ context.Context, _ string, _ string) error {
	panic("unused")
}
func (f *fakeAppRepo) UpdateAppGitURLByID(_ context.Context, _ string, _ string) error {
	panic("unused")
}
func (f *fakeAppRepo) GetAppByID(_ context.Context, _ string) (config.AppConfig, error) {
	panic("unused")
}

func getApps(t *testing.T, handler *AppHandler) (int, []config.AppDescriptor) {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.GetAppsHandler(recorder, httptest.NewRequest(http.MethodGet, "/api/apps", nil))
	var apps []config.AppDescriptor
	if recorder.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &apps))
	}
	return recorder.Code, apps
}

// The cache stores the unfiltered list shared by every account, so the
// visibility filter must apply on the cache-hit path too, a member's request
// right after an admin warmed the cache is the regression this guards.
func TestGetAppsHandlerFiltersAfterCacheRead(t *testing.T) {
	cache2.GetCache().Delete(dashboard.ComputeGetAppsCacheKey())
	t.Cleanup(func() { cache2.GetCache().Delete(dashboard.ComputeGetAppsCacheKey()) })

	appService := services.NewAppService(&fakeAppRepo{apps: []config.AppDescriptor{
		{Id: "app-1", Name: "One"},
		{Id: "app-2", Name: "Two"},
	}})

	// First request, unrestricted (admin view): warms the cache with both apps.
	unrestricted := NewAppHandler(appService, func(context.Context, *services.DashboardPrincipal) (bool, map[string]bool, error) {
		return false, nil, nil
	})
	status, apps := getApps(t, unrestricted)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, apps, 2)

	// Second request, restricted member: served from the warm cache, and
	// still only their app.
	restricted := NewAppHandler(appService, func(context.Context, *services.DashboardPrincipal) (bool, map[string]bool, error) {
		return true, map[string]bool{"app-2": true}, nil
	})
	status, apps = getApps(t, restricted)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, apps, 1)
	require.Equal(t, "app-2", apps[0].Id)

	// A member with no grants gets an empty list, not an error.
	invisible := NewAppHandler(appService, func(context.Context, *services.DashboardPrincipal) (bool, map[string]bool, error) {
		return true, map[string]bool{}, nil
	})
	status, apps = getApps(t, invisible)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, apps)

	// No filter injected (community handler construction): everything shows.
	community := NewAppHandler(appService, nil)
	status, apps = getApps(t, community)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, apps, 2)
}

type mutableAppRepo struct {
	services.SigningKeyWriter
	app config.AppConfig
}

func (f *mutableAppRepo) InsertApp(context.Context, repository.InsertAppParameters) (string, error) {
	panic("unused")
}
func (f *mutableAppRepo) DeleteAppByID(context.Context, string) error { panic("unused") }
func (f *mutableAppRepo) GetApps(context.Context) ([]config.AppDescriptor, error) {
	return nil, nil
}
func (f *mutableAppRepo) UpdateAppNameByID(_ context.Context, _ string, name string) error {
	f.app.Name = name
	return nil
}
func (f *mutableAppRepo) UpdateAppGitURLByID(_ context.Context, _ string, gitURL string) error {
	f.app.GitURL = gitURL
	return nil
}
func (f *mutableAppRepo) GetAppByID(context.Context, string) (config.AppConfig, error) {
	return f.app, nil
}

func updateAppGitURL(t *testing.T, handler *AppHandler, app config.AppConfig, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPatch, "/api/apps/"+app.Id+"/git-url", strings.NewReader(body))
	request = request.WithContext(services.WithApp(request.Context(), app))
	handler.UpdateAppGitURLHandler(recorder, request)
	return recorder
}

func TestUpdateAppGitURLHandlerSavesOrClearsGitURL(t *testing.T) {
	repo := &mutableAppRepo{app: config.AppConfig{Id: "app-1", Name: "Mobile"}}
	handler := NewAppHandler(services.NewAppService(repo), nil)

	recorder := updateAppGitURL(t, handler, repo.app, `{"gitUrl":"https://github.com/acme/mobile.git/"}`)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	require.Equal(t, "https://github.com/acme/mobile", repo.app.GitURL)

	recorder = updateAppGitURL(t, handler, repo.app, `{"gitUrl":""}`)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	require.Empty(t, repo.app.GitURL)
}

func TestUpdateAppGitURLHandlerRejectsInvalidOrMissingGitURL(t *testing.T) {
	repo := &mutableAppRepo{app: config.AppConfig{Id: "app-1", Name: "Mobile"}}
	handler := NewAppHandler(services.NewAppService(repo), nil)

	for name, body := range map[string]string{
		"credentials": `{"gitUrl":"https://user:token@github.com/acme/mobile"}`,
		"missing":     `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			recorder := updateAppGitURL(t, handler, repo.app, body)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
		})
	}
	require.Equal(t, "Mobile", repo.app.Name)
	require.Empty(t, repo.app.GitURL)
}

// A parameter of /certificate selects nothing, as on a server that predates
// rotation: the key comes from the path alone.
func TestDownloadAppCertificateTakesTheKeyFromThePath(t *testing.T) {
	master := make([]byte, 32)
	t.Setenv("DB_KEYS_MASTER_KEY_B64", base64.StdEncoding.EncodeToString(master))
	public, private, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	sealedPublic, err := crypto.SealAESGCM([]byte(public), master, keyStore.AppKeyAAD("app-1", true))
	require.NoError(t, err)
	sealedPrivate, err := crypto.SealAESGCM([]byte(private), master, keyStore.AppKeyAAD("app-1", false))
	require.NoError(t, err)
	nextPublic, nextPrivate, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	sealedNext, err := keyStore.SealKeyPair("app-1", "next", nextPublic, nextPrivate)
	require.NoError(t, err)
	next := config.SigningKey{Keys: sealedNext, CreatedAt: time.Now().UnixMilli()}
	app := config.AppConfig{
		Id:                    "app-1",
		Keys:                  config.KeysConfig{Mode: config.KeysModeDatabase, SealedPublicKey: sealedPublic, SealedPrivateKey: sealedPrivate},
		AdditionalSigningKeys: config.SigningKeys{"next": next},
	}
	handler := NewAppHandler(services.NewAppService(&mutableAppRepo{app: app}), nil)
	router := mux.NewRouter()
	router.HandleFunc("/certificate", handler.DownloadAppCertificateHandler)
	router.HandleFunc("/signing-keys/{KEY_ID}/certificate", handler.DownloadAppCertificateHandler)
	download := func(target string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, target, nil)
		router.ServeHTTP(recorder, request.WithContext(services.WithApp(request.Context(), app)))
		return recorder
	}

	recorder := download("/signing-keys/next/certificate")
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	block, _ := pem.Decode(recorder.Body.Bytes())
	require.NotNil(t, block)
	certificate, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	nextKey, err := crypto.ParseRSAPublicKeyPEM(nextPublic)
	require.NoError(t, err)
	require.True(t, nextKey.Equal(certificate.PublicKey))
	require.Equal(t, http.StatusNotFound, download("/signing-keys/unknown/certificate").Code)

	main := download("/certificate")
	require.Equal(t, http.StatusOK, main.Code, main.Body.String())
	require.Contains(t, main.Body.String(), "BEGIN CERTIFICATE")
	recorder = download("/certificate?keyid=next")
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, main.Body.String(), recorder.Body.String())
}

// A certificate carrying a public key that is not the signing key's would
// download fine and then verify no update, so the route refuses it and says why.
func TestDownloadAppCertificateHandlerRefusesAMismatchedKeyPair(t *testing.T) {
	t.Setenv("DB_KEYS_MASTER_KEY_B64", "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	const appId = "11111111-1111-1111-1111-111111111111"
	publicKey, _, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	_, privateKey, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	masterKey := []byte(keyStore.ReadDBKeysMasterKey())
	sealedPublicKey, err := crypto.SealAESGCM([]byte(publicKey), masterKey, keyStore.AppKeyAAD(appId, true))
	require.NoError(t, err)
	sealedPrivateKey, err := crypto.SealAESGCM([]byte(privateKey), masterKey, keyStore.AppKeyAAD(appId, false))
	require.NoError(t, err)
	app := config.AppConfig{Id: appId, Name: "My App", Keys: config.KeysConfig{
		Mode:             config.KeysModeDatabase,
		SealedPublicKey:  sealedPublicKey,
		SealedPrivateKey: sealedPrivateKey,
	}}

	handler := NewAppHandler(services.NewAppService(&fakeAppRepo{}), nil)
	request := httptest.NewRequest(http.MethodGet, "/api/apps/"+appId+"/certificate", nil)
	recorder := httptest.NewRecorder()
	handler.DownloadAppCertificateHandler(recorder, request.WithContext(services.WithApp(request.Context(), app)))

	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Contains(t, recorder.Body.String(), "does not match its private key")
	require.NotContains(t, recorder.Body.String(), "BEGIN")
}

type signingKeyRepo struct {
	mutableAppRepo
	added int
}

func (r *signingKeyRepo) AddSigningKey(context.Context, string, string, config.SigningKey) error {
	r.added++
	return nil
}

// Secret names sent for a database app are refused, not silently dropped.
func TestAddSigningKeyTakesNoSecretNameForADatabaseApp(t *testing.T) {
	t.Setenv("DB_KEYS_MASTER_KEY_B64", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	app := config.AppConfig{Id: "app-1", Keys: config.KeysConfig{Mode: config.KeysModeDatabase}}
	repo := &signingKeyRepo{}
	handler := NewAppHandler(services.NewAppService(repo), nil)
	admin := services.WithPrincipal(services.WithApp(context.Background(), app), &services.DashboardPrincipal{IsAdmin: true})
	for body, status := range map[string]int{
		"":   http.StatusCreated,
		"{}": http.StatusCreated,
		`{"publicSecret":"public","privateSecret":"private"}`: http.StatusBadRequest,
		"{": http.StatusBadRequest,
	} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/signing-keys", strings.NewReader(body))
		handler.AddSigningKeyHandler(recorder, request.WithContext(admin))
		require.Equal(t, status, recorder.Code, "body %q: %s", body, recorder.Body.String())
	}
	require.Equal(t, 2, repo.added)
}
