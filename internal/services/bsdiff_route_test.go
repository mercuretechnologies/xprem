package services_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"xprem/internal/handlers"
	"xprem/internal/services"

	"github.com/stretchr/testify/assert"
)

func TestAssetRouteServesThePatchWithUploadedContentHeaders(t *testing.T) {
	service, params, patch := services.PatchProtocolFixture(t)
	query := url.Values{
		"h":              {params.Hash},
		"ext":            {params.Extension},
		"platform":       {string(params.Platform)},
		"runtimeVersion": {params.RuntimeVersion},
	}
	r := httptest.NewRequest(http.MethodGet, "http://localhost:3000/assets?"+query.Encode(), nil)
	r.Header.Set("expo-app-id", params.AppID)
	r.Header.Set("expo-channel-name", params.ChannelName)
	r.Header.Set("A-IM", params.AIM)
	r.Header.Set("Expo-Current-Update-ID", params.ExpoCurrentUpdateId)
	r.Header.Set("Expo-Requested-Update-ID", params.RequestedUpdateID)
	r.Header.Set("Accept-Encoding", "gzip, br")
	w := httptest.NewRecorder()

	handlers.NewExpoProtocolHandler(service).HandleAssets(w, r)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, patch, w.Body.Bytes())
	assert.Equal(t, "bsdiff", w.Header().Get("im"))
	assert.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
	assert.Empty(t, w.Header().Get("Content-Encoding"))
	assert.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
	assert.Equal(t, "sandbox; default-src 'none'", w.Result().Header.Get("Content-Security-Policy"))
	assert.Equal(t, "nosniff", w.Result().Header.Get("X-Content-Type-Options"))
}
