package repository_test

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
	"xprem/config"
	"xprem/internal/bucket"
	"xprem/internal/crypto"
	"xprem/internal/database"
	"xprem/internal/database/postgres/pgdb"
	"xprem/internal/handlers"
	"xprem/internal/keyStore"
	"xprem/internal/repository"
	"xprem/internal/services"
	"xprem/internal/services/signingkeytest"

	"github.com/dunglas/httpsfv"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSigningCertificateRotation(t *testing.T) {
	for _, mode := range []config.KeysMode{config.KeysModeDatabase, config.KeysModeAWSSM, config.KeysModeKMS} {
		t.Run(string(mode), func(t *testing.T) { rotateSigningCertificate(t, mode) })
	}
}

func rotateSigningCertificate(t *testing.T, mode config.KeysMode) {
	ctx := t.Context()
	_, pool := setupBranchStore(t)
	t.Setenv("DB_URL", os.Getenv("TEST_DATABASE_URL"))
	t.Setenv("DB_KEYS_MASTER_KEY_B64", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	engine := &database.Engine{DB: pool, Queries: pgdb.New(pool)}
	apps := repository.NewPostgresAppRepository(engine)
	service := services.NewAppService(apps)
	keys := config.KeysConfig{Mode: mode}
	var nextPublicSecret, nextPrivateSecret string
	if mode == config.KeysModeAWSSM {
		set := signingkeytest.UseAWSSecrets(t)
		keyPairSecrets := func(name string) (string, string) {
			public, private, err := crypto.GenerateRSAKeyPair()
			require.NoError(t, err)
			name = uuid.NewString() + "/" + name
			set(name+"-public", public)
			set(name+"-private", private)
			return name + "-public", name + "-private"
		}
		keys.PublicSecretId, keys.PrivateSecretId = keyPairSecrets("main")
		nextPublicSecret, nextPrivateSecret = keyPairSecrets("next")
	}
	var nextKMSKey config.KeysConfig
	if mode == config.KeysModeKMS {
		kms := signingkeytest.UseAWSKMS(t)
		keys, nextKMSKey = kms.NewKey(t), kms.NewKey(t)
	}
	id, err := service.CreateApp(ctx, "rotation", keys)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, apps.DeleteAppByID(context.Background(), id)) })
	if mode == config.KeysModeAWSSM {
		// A key whose secrets this replica never read and cannot read.
		require.NoError(t, apps.AddSigningKey(ctx, id, "gone", config.SigningKey{Keys: config.SecretManagerKeys(mode, "gone-public", "gone-private")}))
	}
	_, err = pool.Exec(ctx, "UPDATE apps SET created_at = now() - interval '9 years' WHERE id = $1", id)
	require.NoError(t, err)
	branches := repository.NewPostgresBranchRepository(engine)
	branchID, err := branches.InsertBranch(ctx, id, "main")
	require.NoError(t, err)
	channels := repository.NewPostgresChannelRepository(engine)
	_, err = channels.InsertChannel(ctx, id, &branchID, "production")
	require.NoError(t, err)
	updates := repository.NewPostgresUpdateRepository(engine)
	protocol := services.NewExpoProtocolService(apps, channels, updates, services.NewUpdateService(updates), services.DefaultBranchRules(), nil, nil, nil)
	handler := handlers.NewExpoProtocolHandler(protocol)
	poll := func(expect string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/manifest", nil)
		req.Header.Set("Expo-App-Id", id)
		req.Header.Set("Expo-Channel-Name", "production")
		req.Header.Set("Expo-Platform", "ios")
		req.Header.Set("Expo-Protocol-Version", "1")
		req.Header.Set("Expo-Runtime-Version", "1")
		req.Header.Set("Expo-Expect-Signature", expect)
		w := httptest.NewRecorder()
		handler.HandleManifest(w, req)
		return w
	}
	certificate := func(keyID string) *x509.Certificate {
		certPEM, err := service.RetrieveAppCertificate(ctx, id, keyID)
		require.NoError(t, err)
		block, _ := pem.Decode([]byte(certPEM))
		require.NotNil(t, block)
		cert, err := x509.ParseCertificate(block.Bytes)
		require.NoError(t, err)
		return cert
	}
	verify := func(header, keyID string, cert *x509.Certificate) []byte {
		w := poll(header)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		_, params, err := mime.ParseMediaType(w.Header().Get("Content-Type"))
		require.NoError(t, err)
		part, err := multipart.NewReader(w.Body, params["boundary"]).NextPart()
		require.NoError(t, err)
		body, err := io.ReadAll(part)
		require.NoError(t, err)
		dict, err := httpsfv.UnmarshalDictionary(part.Header.Values("Expo-Signature"))
		require.NoError(t, err)
		member, ok := dict.Get("keyid")
		require.True(t, ok)
		require.Equal(t, keyID, member.(httpsfv.Item).Value)
		sig, ok := dict.Get("sig")
		require.True(t, ok)
		rawSignature, err := base64.StdEncoding.DecodeString(sig.(httpsfv.Item).Value.(string))
		require.NoError(t, err)
		require.NoError(t, cert.CheckSignature(x509.SHA256WithRSA, body, rawSignature))
		return body
	}

	main := certificate("")
	directive := verify("true", "main", main) // Warm the config and signature caches.
	require.Equal(t, directive, verify("1", "main", main))
	app, err := apps.GetAppByID(ctx, id)
	require.NoError(t, err)
	addNextKey := func() (string, error) { return service.AddSigningKey(ctx, app, nextPublicSecret, nextPrivateSecret) }
	if mode == config.KeysModeKMS {
		addNextKey = func() (string, error) { return service.AddKMSSigningKey(ctx, app, nextKMSKey.KMSKeyAddress) }
	}
	nextID, err := addNextKey()
	require.NoError(t, err)
	next := certificate(nextID)
	require.True(t, next.NotAfter.After(time.Now().AddDate(9, 0, 0)))
	require.Equal(t, next.Raw, certificate(nextID).Raw, "a key has one certificate")
	require.NotEqual(t, main.RawSubjectPublicKeyInfo, next.RawSubjectPublicKeyInfo)
	nextHeader := `sig, keyid="` + nextID + `"`
	require.Equal(t, directive, verify(nextHeader, nextID, next))
	require.Equal(t, http.StatusNotAcceptable, poll(`sig, keyid="unknown"`).Code)

	root := t.TempDir()
	t.Setenv("LOCAL_BUCKET_BASE_PATH", root)
	t.Setenv("STORAGE_MODE", "local")
	bucket.ResetBucketInstance()
	t.Cleanup(bucket.ResetBucketInstance)
	fixture := os.DirFS("../../test/test-updates/test-app-id/branch-legacy/1/1674170951")
	require.NoError(t, os.CopyFS(filepath.Join(root, id, "main", "1", "1674170951"), fixture))
	_, err = branches.CreateRuntimeVersion(ctx, id, "1")
	require.NoError(t, err)
	update, err := updates.CreateUpdate(ctx, id, 1674170951, "main", "1", "ios", "abc", "", nil)
	require.NoError(t, err)
	require.NoError(t, updates.MarkUpdateAsChecked(ctx, *update))
	manifest := verify(`sig, keyid="main"`, "main", main)
	require.Contains(t, string(manifest), `"launchAsset"`)
	require.Equal(t, manifest, verify(nextHeader, nextID, next))

	app, err = apps.GetAppByID(ctx, id)
	require.NoError(t, err)
	switch mode {
	case config.KeysModeAWSSM:
		// A request racing the one above passed the same checks.
		raced := config.SigningKey{Keys: config.SecretManagerKeys(mode, nextPublicSecret, nextPrivateSecret)}
		require.ErrorIs(t, apps.AddSigningKey(ctx, id, uuid.NewString(), raced), repository.ErrSigningKeysChanged)
		// It fails alone: the server and the other keys carry on.
		require.Equal(t, http.StatusInternalServerError, poll(`sig, keyid="gone"`).Code)
		require.Equal(t, manifest, verify(nextHeader, nextID, next))
		require.NoError(t, service.RetireSigningKey(ctx, app, "gone"))
		app, err = apps.GetAppByID(ctx, id)
		require.NoError(t, err)
	case config.KeysModeKMS:
		raced := config.SigningKey{Keys: nextKMSKey}
		require.ErrorIs(t, apps.AddSigningKey(ctx, id, uuid.NewString(), raced), repository.ErrSigningKeysChanged)
	default:
		require.Empty(t, service.PresentApp(ctx, app).AdditionalSigningKeys)
	}
	require.ElementsMatch(t, []string{"main", nextID}, services.SigningKeyIDs(app))
	require.NoError(t, service.RetireSigningKey(ctx, app, "main"))
	require.Equal(t, http.StatusNotAcceptable, poll("true").Code)
	require.Equal(t, http.StatusNotAcceptable, poll(`sig, keyid="main"`).Code)
	_, err = service.RetrieveAppCertificate(ctx, id, "")
	require.ErrorIs(t, err, keyStore.ErrUnknownSigningKey)
	require.Equal(t, manifest, verify(nextHeader, nextID, next))
	require.ErrorIs(t, service.RetireSigningKey(ctx, app, nextID), repository.ErrSigningKeysChanged)
}

func TestConcurrentSigningKeyAddsStopAtTheMaximum(t *testing.T) {
	_, pool := setupBranchStore(t)
	apps := repository.NewPostgresAppRepository(&database.Engine{DB: pool, Queries: pgdb.New(pool)})
	ctx := t.Context()
	mode, key := "database", "key"
	id, err := apps.InsertApp(ctx, repository.InsertAppParameters{
		ID: uuid.NewString(), Name: "maximum", KeysMode: &mode, SealedPrivateKey: &key, SealedPublicKey: &key,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, apps.DeleteAppByID(context.Background(), id)) })

	var adds sync.WaitGroup
	for range 2 * config.MaxSigningKeys {
		adds.Go(func() { _ = apps.AddSigningKey(ctx, id, uuid.NewString(), config.SigningKey{}) })
	}
	adds.Wait()
	app, err := apps.GetAppByID(ctx, id)
	require.NoError(t, err)
	require.Len(t, services.SigningKeyIDs(app), config.MaxSigningKeys)
	_, err = services.NewAppService(apps).AddSigningKey(ctx, app, "", "")
	require.ErrorContains(t, err, "at most 20 signing keys")
}

func TestConcurrentSigningKeyRetirementsKeepAWorkingKey(t *testing.T) {
	_, pool := setupBranchStore(t)
	apps := repository.NewPostgresAppRepository(&database.Engine{DB: pool, Queries: pgdb.New(pool)})
	ctx := t.Context()
	key := "key"
	for mode, main := range map[string]repository.InsertAppParameters{
		"database":               {SealedPrivateKey: &key, SealedPublicKey: &key},
		"aws-secrets-manager":    {AwsSecretIDPrivate: &key, AwsSecretIDPublic: &key},
		"gcp-secret-manager":     {GcpSecretVersionNamePrivate: &key, GcpSecretVersionNamePublic: &key},
		"key-management-service": {KMSKeyAddress: &key},
	} {
		t.Run(mode, func(t *testing.T) {
			main.ID, main.Name, main.KeysMode = uuid.NewString(), "retire", &mode
			id, err := apps.InsertApp(ctx, main)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, apps.DeleteAppByID(context.Background(), id)) })
			require.NoError(t, apps.AddSigningKey(ctx, id, "next", config.SigningKey{}))
			require.NoError(t, apps.AddSigningKey(ctx, id, "unreadable", config.SigningKey{}))

			start := make(chan struct{})
			results := make(chan error, 2)
			for keyID, otherKeyID := range map[string]string{"main": "next", "next": "main"} {
				go func() {
					<-start
					results <- apps.RetireSigningKey(ctx, id, keyID, otherKeyID)
				}()
			}
			close(start)
			first, second := <-results, <-results
			require.True(t, (first == nil && errors.Is(second, repository.ErrSigningKeysChanged)) ||
				(second == nil && errors.Is(first, repository.ErrSigningKeysChanged)), "retirements returned %v and %v", first, second)
			app, err := apps.GetAppByID(ctx, id)
			require.NoError(t, err)
			require.Len(t, services.SigningKeyIDs(app), 2)
		})
	}
}
