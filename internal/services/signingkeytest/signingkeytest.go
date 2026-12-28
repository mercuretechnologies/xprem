// Package signingkeytest holds the signing key tests that the secret manager
// modes share. Only a provider's own package can stand a fake manager in for
// gcp-secret-manager, so each provider package runs them.
package signingkeytest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
	"xprem/config"
	"xprem/internal/crypto"
	"xprem/internal/keyStore"
	"xprem/internal/services"
	"xprem/internal/validation"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// UseAWSSecrets points the AWS SDK at a fake Secrets Manager. The returned
// function gives a secret its value, or removes it when empty. Names must be
// new to the process: the values read are memoized.
func UseAWSSecrets(t *testing.T) (set func(name, value string)) {
	t.Helper()
	var mu sync.Mutex
	values := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ SecretId string }
		_ = json.NewDecoder(r.Body).Decode(&request)
		mu.Lock()
		value := values[request.SecretId]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		if value == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"__type": "ResourceNotFoundException"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"Name": request.SecretId, "SecretString": value})
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_SECRETS_MANAGER", server.URL)
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	return func(name, value string) {
		mu.Lock()
		defer mu.Unlock()
		values[name] = value
	}
}

type appRepo struct {
	services.AppRepository
	app       config.AppConfig
	keptKeyID string
}

func (r *appRepo) AddSigningKey(_ context.Context, _, keyID string, key config.SigningKey) error {
	r.app.AdditionalSigningKeys[keyID] = key
	return nil
}

func (r *appRepo) RetireSigningKey(_ context.Context, _, _, otherKeyID string) error {
	r.keptKeyID = otherKeyID
	return nil
}

// weakKeyPair is a pair that parses and matches, of a size Go only makes and
// signs with when asked to.
func weakKeyPair(t *testing.T) (public, private string) {
	t.Helper()
	t.Setenv("GODEBUG", "rsa1024min=0")
	key, err := rsa.GenerateKey(rand.Reader, 512)
	require.NoError(t, err)
	t.Setenv("GODEBUG", "")
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func keyPair(t *testing.T) (public, private string) {
	t.Helper()
	public, private, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	return public, private
}

func requireCertificateOf(t *testing.T, service *services.AppService, app config.AppConfig, keyID, private string) string {
	t.Helper()
	certificate, err := service.CertificateFor(context.Background(), app, keyID)
	require.NoError(t, err)
	block, _ := pem.Decode([]byte(certificate))
	require.NotNil(t, block)
	parsed, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	signer, err := crypto.ParseRSAPrivateKeyPEM(private)
	require.NoError(t, err)
	require.True(t, signer.PublicKey.Equal(parsed.PublicKey.(*rsa.PublicKey)), "the certificate of %s must verify its signatures", keyID)
	return certificate
}

// Run adds signing keys to an app of a secret manager mode. name makes a
// secret name the mode accepts; a secret never set is refused by the manager.
func Run(t *testing.T, mode config.KeysMode, name func(string) string, set func(name, value string)) {
	t.Setenv("DB_URL", "postgres://fake")
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	mainPublic, mainPrivate := keyPair(t)
	public, private := keyPair(t)
	otherPublic, _ := keyPair(t)
	weakPublic, weakPrivate := weakKeyPair(t)
	for secret, value := range map[string]string{
		"main-public": mainPublic, "main-private": mainPrivate, "main-public-copy": mainPublic, "main-private-copy": mainPrivate,
		"public": public, "private": private, "other-public": otherPublic, "text": "not a key",
		"weak-public": weakPublic, "weak-private": weakPrivate,
	} {
		set(name(secret), value)
	}
	app := config.AppConfig{Id: uuid.NewString(), Name: "app", AdditionalSigningKeys: config.SigningKeys{}}
	app.Keys = config.KeysConfig{Mode: mode, PublicSecretId: name("main-public"), PrivateSecretId: name("main-private")}
	if mode == config.KeysModeGCPSM {
		app.Keys = config.KeysConfig{Mode: mode, PublicSecretVersionName: name("main-public"), PrivateSecretVersionName: name("main-private")}
	}
	repo := &appRepo{app: app}
	service := services.NewAppService(repo)
	ctx := context.Background()

	refused := map[string]struct{ public, private, field, message string }{
		"no name":                       {"", name("private"), "publicSecret", "is required"},
		"unreadable public secret":      {name("missing"), name("private"), "publicSecret", "could not be read"},
		"unreadable private secret":     {name("public"), name("missing"), "privateSecret", "could not be read"},
		"public secret is no key":       {name("text"), name("private"), "publicSecret", "not a PEM-encoded RSA public key"},
		"private secret is no key":      {name("public"), name("public"), "privateSecret", "not a PEM-encoded RSA private key"},
		"halves of two pairs":           {name("other-public"), name("private"), "publicSecret", "does not match"},
		"a key Go refuses to sign with": {name("weak-public"), name("weak-private"), "privateSecret", "cannot sign"},
		"a key pasted as its name":      {name("public"), private, "privateSecret", "must be"},
		"a base64 key as its name":      {name("public"), base64.StdEncoding.EncodeToString([]byte(private)), "privateSecret", "must be"},
		"the main key":                  {name("main-public"), name("main-private"), "publicSecret", `already signing key "main"`},
		"the main key in other secrets": {name("main-public-copy"), name("main-private-copy"), "publicSecret", `already signing key "main"`},
	}
	for label, c := range refused {
		_, err := service.AddSigningKey(ctx, repo.app, c.public, c.private)
		var invalid *validation.Error
		if assert.ErrorAs(t, err, &invalid, label) {
			assert.Equal(t, c.field, invalid.Field, label)
			assert.Contains(t, invalid.Message, c.message, label)
			assert.NotContains(t, invalid.Message, "-----BEGIN", label)
		}
	}
	require.Empty(t, repo.app.AdditionalSigningKeys, "a refused key must not be stored")

	keyID, err := service.AddSigningKey(ctx, repo.app, name("public"), name("private"))
	require.NoError(t, err)
	assert.Equal(t, config.SecretManagerKeys(mode, name("public"), name("private")), repo.app.AdditionalSigningKeys[keyID].Keys,
		"only the two names are stored")

	signingKey, err := keyStore.PrivateSigningKey(repo.app, keyID)
	require.NoError(t, err)
	assert.Equal(t, private, signingKey)
	for id, signer := range map[string]string{config.MainSigningKeyID: mainPrivate, keyID: private} {
		certificate := requireCertificateOf(t, service, repo.app, id, signer)
		again, err := service.CertificateFor(ctx, repo.app, id)
		require.NoError(t, err)
		assert.Equal(t, certificate, again, "a key has one certificate")
	}
	_, err = service.AddSigningKey(ctx, repo.app, name("public"), name("private"))
	assert.ErrorContains(t, err, "already signing key")

	// The value of the only other key is still in memory, its secret is gone.
	set(name("private"), "")
	require.ErrorIs(t, service.RetireSigningKey(ctx, repo.app, config.MainSigningKeyID), services.ErrNoOtherWorkingSigningKey)
	require.Empty(t, repo.keptKeyID)
	// Readable again, but its two halves do not match, then its certificate has expired.
	set(name("private"), mainPrivate)
	require.ErrorIs(t, service.RetireSigningKey(ctx, repo.app, config.MainSigningKeyID), services.ErrNoOtherWorkingSigningKey)
	set(name("private"), private)
	valid := repo.app.AdditionalSigningKeys[keyID]
	repo.app.AdditionalSigningKeys[keyID] = config.SigningKey{Keys: valid.Keys, CreatedAt: time.Now().AddDate(-11, 0, 0).UnixMilli()}
	require.ErrorIs(t, service.RetireSigningKey(ctx, repo.app, config.MainSigningKeyID), services.ErrNoOtherWorkingSigningKey)
	repo.app.AdditionalSigningKeys[keyID] = valid
	require.NoError(t, service.RetireSigningKey(ctx, repo.app, config.MainSigningKeyID))
	require.Equal(t, keyID, repo.keptKeyID)

	// Refused here, then corrected in place and added through another replica:
	// this one still holds the refused pair in memory.
	set(name("fixed-public"), mainPublic)
	set(name("fixed-private"), mainPrivate)
	_, err = service.AddSigningKey(ctx, repo.app, name("fixed-public"), name("fixed-private"))
	require.ErrorContains(t, err, "already signing key")
	fixedPublic, fixedPrivate := keyPair(t)
	set(name("fixed-public"), fixedPublic)
	set(name("fixed-private"), fixedPrivate)
	repo.app.AdditionalSigningKeys["fixed"] = config.SigningKey{Keys: config.SecretManagerKeys(mode, name("fixed-public"), name("fixed-private"))}
	requireCertificateOf(t, service, repo.app, "fixed", fixedPrivate)

	// As on a replica that never read them: the first read of a secret is the
	// one aws.FetchSecret exits on.
	repo.app.Keys.PrivateSecretId, repo.app.Keys.PrivateSecretVersionName = name("gone"), name("gone")
	repo.app.AdditionalSigningKeys["gone"] = config.SigningKey{
		Keys: config.SecretManagerKeys(mode, name("gone-public"), name("gone-private")), CreatedAt: time.Now().UnixMilli(),
	}
	_, err = keyStore.PrivateSigningKey(repo.app, "gone")
	assert.Error(t, err)
	_, err = service.CertificateFor(ctx, repo.app, "gone")
	assert.Error(t, err)
	_, err = service.CertificateFor(ctx, repo.app, config.MainSigningKeyID)
	assert.Error(t, err)
	_, err = service.AddSigningKey(ctx, repo.app, name("main-public-copy"), name("main-private-copy"))
	assert.NoError(t, err, "an unreadable key is not compared")
	set(name("gone"), mainPrivate)
	_, err = keyStore.ReadSecret(mode, name("gone"))
	assert.NoError(t, err, "the failed read of the comparison must not be answered to a manifest request")
	signingKey, err = keyStore.PrivateSigningKey(repo.app, keyID)
	require.NoError(t, err)
	assert.Equal(t, private, signingKey)

	// Readable again: the key a retirement relies on signs at once.
	set(name("gone-public"), public)
	set(name("gone-private"), private)
	repo.app.AdditionalSigningKeys = config.SigningKeys{"gone": repo.app.AdditionalSigningKeys["gone"]}
	require.NoError(t, service.RetireSigningKey(ctx, repo.app, config.MainSigningKeyID))
	_, err = keyStore.PrivateSigningKey(repo.app, "gone")
	assert.NoError(t, err)

	assert.NotContains(t, logs.String(), "-----BEGIN")
}
