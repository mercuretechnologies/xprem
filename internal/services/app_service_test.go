package services

import (
	"testing"
	"xprem/config"
	"xprem/internal/auditlog"
	"xprem/internal/crypto"
	"xprem/internal/keyStore"
	"xprem/internal/validation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckSecretKeyPair(t *testing.T) {
	keysConfig := config.KeysConfig{
		Mode:                     config.KeysModeGCPSM,
		PublicSecretVersionName:  "projects/p/secrets/xprem-public/versions/latest",
		PrivateSecretVersionName: "projects/p/secrets/xprem-private/versions/latest",
	}
	publicKey, privateKey, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	otherPublicKey, _, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)

	require.NoError(t, checkSecretKeyPair(keysConfig, publicKey, privateKey))

	rejected := map[string]struct {
		publicKey, privateKey, field, reason string
	}{
		"unrelated keys":   {otherPublicKey, privateKey, "keysConfig", "does not match"},
		"swapped secrets":  {privateKey, publicKey, "keysConfig.publicSecretVersionName", "not a PEM-encoded RSA public key"},
		"same secret":      {publicKey, publicKey, "keysConfig.privateSecretVersionName", "not a PEM-encoded RSA private key"},
		"not a PEM secret": {"some other secret", privateKey, "keysConfig.publicSecretVersionName", "not a PEM-encoded RSA public key"},
	}
	for name, tc := range rejected {
		t.Run(name, func(t *testing.T) {
			err := checkSecretKeyPair(keysConfig, tc.publicKey, tc.privateKey)
			var valErr *validation.Error
			require.ErrorAs(t, err, &valErr, "must answer 400, not 500")
			assert.Equal(t, tc.field, valErr.Field)
			assert.Contains(t, valErr.Message, tc.reason)
		})
	}
}

// certificateApp is a mode=database app holding the given key pair, the way
// GetAppByID hydrates it. The certificate path is the same for the
// gcp-secret-manager mode, which only reads the two PEM values elsewhere.
func certificateApp(t *testing.T, publicKey, privateKey string) config.AppConfig {
	t.Helper()
	const appId = "11111111-1111-1111-1111-111111111111"
	masterKey := []byte(keyStore.ReadDBKeysMasterKey())
	sealedPublicKey, err := crypto.SealAESGCM([]byte(publicKey), masterKey, keyStore.AppKeyAAD(appId, true))
	require.NoError(t, err)
	sealedPrivateKey, err := crypto.SealAESGCM([]byte(privateKey), masterKey, keyStore.AppKeyAAD(appId, false))
	require.NoError(t, err)
	return config.AppConfig{
		Id:        appId,
		Name:      "My App",
		CreatedAt: 1765000000000,
		Keys: config.KeysConfig{
			Mode:             config.KeysModeDatabase,
			SealedPublicKey:  sealedPublicKey,
			SealedPrivateKey: sealedPrivateKey,
		},
	}
}

func TestCertificateForRejectsAMismatchedKeyPair(t *testing.T) {
	t.Setenv("DB_KEYS_MASTER_KEY_B64", "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	publicKey, privateKey, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)
	otherPublicKey, _, err := crypto.GenerateRSAKeyPair()
	require.NoError(t, err)

	recorder := &fakeAuditRecorder{}
	appService := NewAppService(&fakeMgmtAppRepo{apps: map[string]config.AppConfig{}})
	appService.SetOnAuditEvent(recorder.Record)
	ctx := adminManagementCtx()

	_, err = appService.CertificateFor(ctx, certificateApp(t, otherPublicKey, privateKey), "")
	require.ErrorIs(t, err, crypto.ErrKeyPairMismatch)
	assert.Empty(t, recorder.events, "no certificate was served, so nothing to audit")

	certificate, err := appService.CertificateFor(ctx, certificateApp(t, publicKey, privateKey), "")
	require.NoError(t, err)
	assert.Contains(t, certificate, "BEGIN CERTIFICATE")
	require.Len(t, recorder.events, 1)
	assert.Equal(t, auditlog.ActionCertificateDownloaded, recorder.events[0].Action)
}
