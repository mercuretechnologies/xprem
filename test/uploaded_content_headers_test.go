package test

import (
	"net/http/httptest"
	"strings"
	"testing"
	"xprem/internal/types"
	"xprem/internal/update"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertUploadedContentHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	assert.Equal(t, "sandbox; default-src 'none'", w.Result().Header.Get("Content-Security-Policy"))
	assert.Equal(t, "nosniff", w.Result().Header.Get("X-Content-Type-Options"))
}

func TestAssetResponsesCarryUploadedContentHeaders(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	blobURL := func(hash, ext string) string {
		assetURL, err := update.BuildBlobAssetURL("http://localhost:3000/assets", hash, ext, types.Platform("android"))
		require.NoError(t, err)
		return assetURL
	}
	bundleURL := blobURL(androidBundleBlobHash, ".bundle")
	pngURL := blobURL(pngBlobHash, ".png")
	plainText := "text/plain; charset=utf-8"

	cases := []struct {
		name            string
		url             string
		appId           string
		headers         map[string]string
		wantStatus      int
		wantContentType string
		wantEncoding    string
		wantBody        string
	}{
		{name: "launch bundle", url: bundleURL, wantStatus: 200, wantContentType: "application/javascript",
			wantBody: string(fixtureBlob(t, androidBundleBlobHash))},
		{name: "launch bundle, gzip", url: bundleURL, headers: map[string]string{"Accept-Encoding": "gzip"},
			wantStatus: 200, wantContentType: "application/javascript", wantEncoding: "gzip"},
		{name: "launch bundle, brotli", url: bundleURL, headers: map[string]string{"Accept-Encoding": "br"},
			wantStatus: 200, wantContentType: "application/javascript", wantEncoding: "br"},
		{name: "image", url: pngURL, wantStatus: 200, wantContentType: "image/png",
			wantBody: string(fixtureBlob(t, pngBlobHash))},
		{name: "image, gzip", url: pngURL, headers: map[string]string{"Accept-Encoding": "gzip"},
			wantStatus: 200, wantContentType: "image/png", wantEncoding: "gzip"},
		{name: "range request", url: pngURL, headers: map[string]string{"Range": "bytes=0-15"},
			wantStatus: 200, wantContentType: "image/png", wantBody: string(fixtureBlob(t, pngBlobHash))},
		{name: "conditional request", url: pngURL,
			headers:    map[string]string{"If-None-Match": "*", "If-Modified-Since": "Mon, 01 Jan 2035 00:00:00 GMT"},
			wantStatus: 200, wantContentType: "image/png", wantBody: string(fixtureBlob(t, pngBlobHash))},
		{name: "unknown blob", url: blobURL("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", ".png"),
			wantStatus: 404, wantContentType: plainText, wantBody: "Asset not found\n"},
		{name: "malformed hash", url: "http://localhost:3000/assets?h=..%2F..%2Fetc%2Fpasswd&ext=png&platform=android",
			wantStatus: 400, wantContentType: plainText, wantBody: "Invalid asset hash\n"},
		{name: "invalid platform", url: "http://localhost:3000/assets?h=" + pngBlobHash + "&ext=png&platform=blackberry",
			wantStatus: 400, wantContentType: plainText, wantBody: "Invalid platform\n"},
		{name: "unknown app", url: pngURL, appId: "this-id-is-not-in-apps-json",
			wantStatus: 404, wantContentType: plainText, wantBody: "Unknown app id\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", tc.url, nil)
			appId := tc.appId
			if appId == "" {
				appId = "test-app-id"
			}
			r.Header.Set("expo-app-id", appId)
			for key, value := range tc.headers {
				r.Header.Set(key, value)
			}
			testContainer().ExpoProtocolHandler.HandleAssets(w, r)

			assertUploadedContentHeaders(t, w)
			assert.Equal(t, tc.wantStatus, w.Code)
			assert.Equal(t, tc.wantContentType, w.Header().Get("Content-Type"))
			assert.Equal(t, tc.wantEncoding, w.Header().Get("Content-Encoding"))
			if tc.wantEncoding == "" {
				assert.Equal(t, tc.wantBody, w.Body.String())
			}
		})
	}
}

func TestManifestResponsesCarryUploadedContentHeaders(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockWorkingExpoResponse("staging")

	cases := []struct {
		name            string
		headers         map[string]string
		wantStatus      int
		wantContentType string
		wantPart        string
	}{
		{name: "update", wantStatus: 200, wantContentType: "multipart/mixed; boundary=", wantPart: "manifest"},
		{name: "directive", headers: map[string]string{"expo-current-update-id": "04b793a0-b6ab-fd4f-308c-b91d812adec2"},
			wantStatus: 200, wantContentType: "multipart/mixed; boundary=", wantPart: "directive"},
		{name: "refusal", headers: map[string]string{"expo-platform": "blackberry"},
			wantStatus: 400, wantContentType: "text/plain; charset=utf-8"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "http://localhost:3000/manifest", nil)
			r.Header.Set("expo-platform", "android")
			r.Header.Set("expo-runtime-version", "1")
			r.Header.Set("expo-protocol-version", "1")
			r.Header.Set("expo-channel-name", "staging")
			r.Header.Set("expo-app-id", "test-app-id")
			for key, value := range tc.headers {
				r.Header.Set(key, value)
			}
			testContainer().ExpoProtocolHandler.HandleManifest(w, r)

			assertUploadedContentHeaders(t, w)
			assert.Equal(t, tc.wantStatus, w.Code)
			assert.True(t, strings.HasPrefix(w.Header().Get("Content-Type"), tc.wantContentType),
				"unexpected Content-Type %q", w.Header().Get("Content-Type"))
			if tc.wantPart == "" {
				return
			}
			parts, err := ParseMultipartMixedResponse(w.Header().Get("Content-Type"), w.Body.Bytes())
			require.NoError(t, err)
			require.Len(t, parts, 1)
			assert.True(t, IsMultipartPartWithName(parts[0], tc.wantPart))
		})
	}
}
