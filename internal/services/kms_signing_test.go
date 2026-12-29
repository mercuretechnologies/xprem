package services_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
	"xprem/config"
	"xprem/internal/services"
	"xprem/internal/services/signingkeytest"
	"xprem/internal/validation"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type kmsAppRepo struct {
	services.AppRepository
	apps  map[string]config.AppConfig
	added []config.SigningKey
}

func (r *kmsAppRepo) GetAppByID(_ context.Context, id string) (config.AppConfig, error) {
	return r.apps[id], nil
}

func (r *kmsAppRepo) AddSigningKey(_ context.Context, _, _ string, key config.SigningKey) error {
	r.added = append(r.added, key)
	return nil
}

func newKMSApp(keys config.KeysConfig) config.AppConfig {
	return config.AppConfig{Id: uuid.NewString(), Name: "app", Keys: keys}
}

func TestKMSOutageStopsOnlyTheRequestsOfItsKey(t *testing.T) {
	kms := signingkeytest.UseAWSKMS(t)
	refused, healthy, neverAsked := newKMSApp(kms.NewKey(t)), newKMSApp(kms.NewKey(t)), newKMSApp(kms.NewKey(t))
	protocol := services.NewExpoProtocolService(&kmsAppRepo{apps: map[string]config.AppConfig{refused.Id: refused, healthy.Id: healthy, neverAsked.Id: neverAsked}},
		nil, nil, nil, nil, nil, nil, nil)
	poll := func(app config.AppConfig) int {
		w := httptest.NewRecorder()
		protocol.PutNoUpdateAvailableInResponse(t.Context(), w, services.ManifestRequestParams{
			AppID: app.Id, ProtocolVersion: 1, SigningKeyID: config.MainSigningKeyID,
		})
		assert.NotContains(t, w.Body.String(), "arn:aws")
		return w.Code
	}

	// Long enough for every request of the burst to find no cached signature.
	kms.OnSign = func() { time.Sleep(200 * time.Millisecond) }
	var burst sync.WaitGroup
	for range 50 {
		burst.Go(func() { assert.Equal(t, http.StatusOK, poll(healthy)) })
	}
	burst.Wait()
	assert.Equal(t, 1, kms.Signatures(healthy.Keys))

	kms.RefuseToSign(refused.Keys, true)
	for range 5 {
		assert.Equal(t, http.StatusInternalServerError, poll(refused))
	}
	assert.Equal(t, http.StatusOK, poll(neverAsked))
	assert.Equal(t, 1, kms.Signatures(neverAsked.Keys), "the other keys still sign")
	assert.Equal(t, http.StatusInternalServerError, poll(refused))
	assert.Equal(t, 1, kms.Signatures(refused.Keys), "the service gets a pause after a failure")

	// An operator is not held by the pause, and a signature made for them ends it.
	kms.RefuseToSign(refused.Keys, false)
	t.Setenv("DB_URL", "postgres://fake")
	_, err := services.NewAppService(nil).CertificateFor(t.Context(), refused, "")
	require.NoError(t, err)
	t.Setenv("DB_URL", "")
	assert.Equal(t, http.StatusOK, poll(refused))
}

func TestKMSKeyIsCheckedBeforeItIsAdded(t *testing.T) {
	kms := signingkeytest.UseAWSKMS(t)
	app := newKMSApp(kms.NewKey(t))
	repo := &kmsAppRepo{}
	service := services.NewAppService(repo)

	cannotSign := kms.NewKey(t)
	kms.RefuseToSign(cannotSign, true)
	for message, address := range map[string]string{
		"could not be read":          "arn:aws:kms:eu-west-1:123456789012:key/unknown",
		"did not sign":               cannotSign.KMSKeyAddress,
		`already signing key "main"`: kms.CopyKey(app.Keys).KMSKeyAddress,
		"must be the address":        "alias/my-key",
	} {
		_, err := service.AddKMSSigningKey(t.Context(), app, address)
		var refused *validation.Error
		if assert.ErrorAs(t, err, &refused, message) {
			assert.Contains(t, refused.Message, message)
			assert.NotContains(t, refused.Message, "AccessDenied")
		}
	}
	require.Empty(t, repo.added)
}
