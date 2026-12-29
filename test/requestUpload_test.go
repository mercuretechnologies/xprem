package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"xprem/internal/bucket"
	cache2 "xprem/internal/cache"
	"xprem/internal/crypto"
	"xprem/internal/services"
	"xprem/internal/types"
	"xprem/internal/update"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createUploadRequest(t *testing.T, projectRoot, branch, runtimeVersion, sampleUpdatePath, headerKey, headerValue string, platform types.Platform) (*httptest.ResponseRecorder, *mux.Router, *mux.Route, *http.Request) {
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := fmt.Sprintf("http://localhost:3000/test-app-id/requestUploadUrl/%s?runtimeVersion=%s&platform=%s&commitHash=abc123", branch, runtimeVersion, platform)
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set(headerKey, headerValue)
	uploadRequestsInput := ComputeUploadRequestsInput(sampleUpdatePath, platform)
	uploadRequestsInputJSON, err := json.Marshal(uploadRequestsInput)
	if err != nil {
		t.Fatalf("Error marshalling uploadRequestsInput: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(uploadRequestsInputJSON))
	return w, mux.NewRouter(), nil, r
}

func TestRequestUploadUrlWithoutBearer(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	sampleUpdatePath := filepath.Join(projectRoot, "/test/sample-exports/bundles-layout")
	w, _, _, r := createUploadRequest(t, projectRoot, "DO_NOT_USE", "1", sampleUpdatePath, "Authorization", "Bearer expo_alternative_token", "ios")
	serveThroughRouter(w, r)
	assert.Equal(t, 401, w.Code, "Expected status code 401")
	assert.Equal(t, "Error validating auth\n", w.Body.String(), "Expected error message")
}

func TestRequestUploadUrlWithBadBearer(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	sampleUpdatePath := filepath.Join(projectRoot, "/test/sample-exports/bundles-layout")
	w, _, _, r := createUploadRequest(t, projectRoot, "DO_NOT_USE", "1", sampleUpdatePath, "Authorization", "Bearer expo_bad_token", "ios")
	serveThroughRouter(w, r)
	assert.Equal(t, 401, w.Code, "Expected status code 401")
	assert.Equal(t, "Error validating auth\n", w.Body.String(), "Expected error message")
}

func TestRequestUploadUrlWithoutRuntimeVersion(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := "http://localhost:3000/test-app-id/requestUploadUrl/DO_NOT_USE"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set("Authorization", "Bearer expo_test_token")
	sampleUpdatePath := filepath.Join(projectRoot, "/test/sample-exports/bundles-layout")
	uploadRequestsInput := ComputeUploadRequestsInput(sampleUpdatePath, "android")
	uploadRequestsInputJSON, err := json.Marshal(uploadRequestsInput)
	if err != nil {
		t.Fatalf("Error marshalling uploadRequestsInput: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(uploadRequestsInputJSON))
	serveThroughRouter(w, r)
	assert.Equal(t, 400, w.Code, "Expected status code 400")
	assert.Equal(t, "No runtime version provided\n", w.Body.String(), "Expected error message")
}

func TestRequestUploadUrlWithBadRequestBody(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := "http://localhost:3000/test-app-id/requestUploadUrl/DO_NOT_USE?runtimeVersion=1"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set("Authorization", "Bearer expo_test_token")
	uploadRequestsInputJSON, err := json.Marshal(map[string]string{"id": "4"})
	if err != nil {
		t.Fatalf("Error marshalling uploadRequestsInput: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(uploadRequestsInputJSON))
	serveThroughRouter(w, r)
	assert.Equal(t, 400, w.Code, "Expected status code 400")
	assert.Equal(t, "No file names provided\n", w.Body.String(), "Expected error message")
}

func TestRequestUploadUrlRejectsMissingHash(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := "http://localhost:3000/test-app-id/requestUploadUrl/DO_NOT_USE?runtimeVersion=1"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set("Authorization", "Bearer expo_test_token")
	body, err := json.Marshal(map[string]any{
		"files": []map[string]string{{"path": "metadata.json", "role": "config"}},
	})
	if err != nil {
		t.Fatalf("Error marshalling body: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	serveThroughRouter(w, r)
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "invalid hash")
}

func TestRequestUploadUrlRejectsMalformedManifestKey(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	sample := filepath.Join(projectRoot, "test", "sample-exports", "bundles-layout")
	body := ComputeUploadRequestsInput(sample, "android")
	for i := range body.Files {
		if body.Files[i].Role == services.FileRoleLaunch {
			// A sha256 base64url where an md5 hex belongs: the shape the CLI
			// would send if the two digests were ever swapped.
			body.Files[i].Key = body.Files[i].Hash
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("Error marshalling body: %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "http://localhost:3000/test-app-id/requestUploadUrl/DO_NOT_USE?runtimeVersion=1&platform=android", bytes.NewReader(payload))
	r.Header.Set("Authorization", "Bearer expo_test_token")
	serveThroughRouter(w, r)
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "invalid key")
}

func TestRequestUploadUrlRejectsMalformedHash(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := "http://localhost:3000/test-app-id/requestUploadUrl/DO_NOT_USE?runtimeVersion=1"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set("Authorization", "Bearer expo_test_token")
	body, err := json.Marshal(map[string]any{
		"files": []map[string]string{{"path": "metadata.json", "hash": "not-a-hash", "role": "config"}},
	})
	if err != nil {
		t.Fatalf("Error marshalling body: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	serveThroughRouter(w, r)
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "invalid hash")
}

func TestRequestUploadUrlWithBadFilenamesType(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := "http://localhost:3000/test-app-id/requestUploadUrl/DO_NOT_USE?runtimeVersion=1"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set("Authorization", "Bearer expo_test_token")
	uploadRequestsInputJSON, err := json.Marshal(map[string]int{"files": 1})
	if err != nil {
		t.Fatalf("Error marshalling uploadRequestsInput: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(uploadRequestsInputJSON))
	serveThroughRouter(w, r)
	assert.Equal(t, 400, w.Code, "Expected status code 400")
	assert.Equal(t, "Invalid JSON body\n", w.Body.String(), "Expected error message")
}

func TestRequestUploadUrlWithSampleUpdate(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := "http://localhost:3000/test-app-id/requestUploadUrl/DO_NOT_USE?runtimeVersion=1&platform=android&commitHash=abc123"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set("Authorization", "Bearer expo_test_token")
	sampleUpdatePath := filepath.Join(projectRoot, "/test/sample-exports/bundles-layout")
	uploadRequestsInput := ComputeUploadRequestsInput(sampleUpdatePath, "android")
	uploadRequestsInputJSON, err := json.Marshal(uploadRequestsInput)
	if err != nil {
		t.Fatalf("Error marshalling uploadRequestsInput: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(uploadRequestsInputJSON))
	serveThroughRouter(w, r)
	assert.Equal(t, 200, w.Code, "Expected status code 200")
	var responseBody struct {
		UpdateId       int64                      `json:"updateId"`
		UploadRequests []bucket.FileUploadRequest `json:"uploadRequests"`
	}
	if err := json.NewDecoder(w.Body).Decode(&responseBody); err != nil {
		assert.Fail(t, "Expected valid JSON response")
	}
	uploadRequests := responseBody.UploadRequests
	assert.Len(t, uploadRequests, 4, "Expected 4 file upload requests")
	updateIdHeader := w.Header().Get("expo-update-id")
	assert.NotEmpty(t, updateIdHeader, "Expected non-empty update ID")
	for _, req := range uploadRequests {
		parsedUrl, err := url.Parse(req.RequestUploadUrl)
		assert.Nil(t, err, "Expected valid URL")
		assert.Equal(t, "http", parsedUrl.Scheme, "Expected HTTP scheme")
		assert.Equal(t, "localhost:3000", parsedUrl.Host, "Expected localhost:3000 host")
		assert.Equal(t, "/test-app-id/uploadLocalFile", parsedUrl.Path, "Expected /{appId}/uploadLocalFile path")
		assert.Empty(t, parsedUrl.RawQuery)
		token := req.Headers[bucket.LocalUploadTokenHeader]
		assert.NotEmpty(t, token, "Expected non-empty token")
		claims := jwt.MapClaims{}
		decoded, err := crypto.DecodeAndExtractJWTToken("test_jwt_secret", token, claims)
		assert.Nil(t, err, "Expected valid JWT token")
		if !decoded.Valid {
			assert.Fail(t, "Expected valid JWT token")
		}
		key, ok := claims["key"].(string)
		assert.True(t, ok, "Expected key to be a string")
		assert.NotEmpty(t, key, "Expected non-empty key")
		sub, ok := claims["sub"].(string)
		assert.True(t, ok, "Expected sub to be a string")
		assert.Equal(t, "test_username", sub, "Expected test_username sub")
	}
	var (
		ws   = make([]*httptest.ResponseRecorder, len(uploadRequests))
		errs = make(chan error, len(uploadRequests))
		wg   sync.WaitGroup
	)
	for i, req := range uploadRequests {
		wg.Add(1)
		go func(index int, uploadReq bucket.FileUploadRequest) {
			defer wg.Done()
			ws[index] = httptest.NewRecorder()
			body := &bytes.Buffer{}
			writer := multipart.NewWriter(body)
			filePath := filepath.Join(projectRoot, "/test/sample-exports/bundles-layout", uploadReq.FilePath)
			fileBuffer, err := os.Open(filePath)
			if err != nil {
				errs <- err
				return
			}
			part, err := writer.CreateFormFile(uploadReq.FileName, uploadReq.FileName)
			if err != nil {
				errs <- err
				return
			}
			_, err = io.Copy(part, fileBuffer)
			if err != nil {
				errs <- err
				return
			}
			_ = writer.Close()
			parsedUrl, err := url.Parse(uploadReq.RequestUploadUrl)
			if err != nil {
				errs <- err
				return
			}
			uploadFileReq := httptest.NewRequest("PUT", parsedUrl.RequestURI(), body)
			uploadFileReq.Header.Set(bucket.LocalUploadTokenHeader, uploadReq.Headers[bucket.LocalUploadTokenHeader])
			uploadFileReq.Header.Set("Content-Type", writer.FormDataContentType())
			uploadFileReq.Header.Set("Authorization", "Bearer expo_test_token")
			serveThroughRouter(ws[index], uploadFileReq)
			if ws[index].Code != 200 {
				errs <- fmt.Errorf("Upload failed with status %d", ws[index].Code)
			}
		}(i, req)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.Nil(t, err, "Expected no errors")
	}
	for i, rec := range ws {
		assert.Equal(t, 200, rec.Code, "Expected status code 200")
		// The launch asset and the assets are addressed by content; the config
		// files wait in .uploads/ until the update is marked as uploaded.
		expectedFile := filepath.Join(projectRoot, "updates", "test-app-id", "cas", uploadRequests[i].Hash)
		if path := uploadRequests[i].FilePath; path == "metadata.json" || path == "expoConfig.json" {
			expectedFile = filepath.Join(projectRoot, "updates", "test-app-id", "DO_NOT_USE", "1", updateIdHeader, ".uploads", path)
		}
		if _, err := os.Open(expectedFile); err != nil {
			assert.Nil(t, err, "Expected no errors when opening uploaded file")
		}
	}
	lastUpdate, err := testLatestUpdate("test-app-id", "DO_NOT_USE", "1", "android")
	if err != nil {
		t.Fatalf("Error getting latest update: %v", err)
	}
	assert.Nil(t, lastUpdate, "Expected nil")
	qMark := "http://localhost:3000/test-app-id/markUpdateAsUploaded/DO_NOT_USE?platform=android&runtimeVersion=1&updateId=" + updateIdHeader
	wMark := httptest.NewRecorder()
	rMark := httptest.NewRequest("POST", qMark, nil)
	rMark.Header.Set("Authorization", "Bearer expo_test_token")
	serveThroughRouter(wMark, rMark)
	assert.Equal(t, 200, wMark.Code, "Expected status code 200")
	lastUpdate, err = testLatestUpdate("test-app-id", "DO_NOT_USE", "1", "android")
	if err != nil {
		t.Fatalf("Error getting latest update: %v", err)
	}
	require.NotNil(t, lastUpdate, "Expected non-nil")
	assert.Equal(t, updateIdHeader, lastUpdate.UpdateId, "Expected update ID to match")
	updateDir := filepath.Join(projectRoot, "updates", "test-app-id", "DO_NOT_USE", "1", updateIdHeader)
	assert.FileExists(t, filepath.Join(updateDir, "metadata.json"))
	assert.FileExists(t, filepath.Join(updateDir, "expoConfig.json"))
	assert.NoDirExists(t, filepath.Join(updateDir, ".uploads"))
	var markResponse struct {
		UpdateUUID string `json:"updateUUID"`
	}
	require.NoError(t, json.NewDecoder(wMark.Body).Decode(&markResponse))
	metadata, err := update.GetMetadata(context.Background(), *lastUpdate)
	require.NoError(t, err)
	assert.Equal(t, crypto.ConvertSHA256HashToUUID(metadata.ID), markResponse.UpdateUUID)
}

func TestRequestUploadUrlWithValidExpoSession(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := "http://localhost:3000/test-app-id/requestUploadUrl/DO_NOT_USE?runtimeVersion=1&platform=android&commitHash=abc123"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set("expo-session", "expo_test_session")
	sampleUpdatePath := filepath.Join(projectRoot, "/test/sample-exports/bundles-layout")
	uploadRequestsInput := ComputeUploadRequestsInput(sampleUpdatePath, "android")
	uploadRequestsInputJSON, err := json.Marshal(uploadRequestsInput)
	if err != nil {
		t.Fatalf("Error marshalling uploadRequestsInput: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(uploadRequestsInputJSON))
	serveThroughRouter(w, r)
	assert.Equal(t, 200, w.Code, "Expected status code 200")
	assert.NotEmpty(t, w.Header().Get("expo-update-id"), "Expected non-empty update ID")
}

func TestShouldPreserveCacheOnUploadRequest(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "/test/test-updates"))
	mockWorkingExpoResponse("staging")
	qManifest := "http://localhost:3000/manifest"
	wManifest := httptest.NewRecorder()
	rManifest := httptest.NewRequest("GET", qManifest, nil)
	rManifest.Header.Add("expo-platform", "android")
	rManifest.Header.Add("expo-runtime-version", "1")
	rManifest.Header.Add("expo-protocol-version", "1")
	rManifest.Header.Add("expo-expect-signature", "true")
	rManifest.Header.Add("expo-channel-name", "staging")
	rManifest.Header.Add("expo-app-id", "test-app-id")
	testContainer().ExpoProtocolHandler.HandleManifest(wManifest, rManifest)
	assert.Equal(t, 200, wManifest.Code, "Expected status code 200")

	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := "http://localhost:3000/test-app-id/requestUploadUrl/branch-1?runtimeVersion=1&platform=android&commitHash=abc123"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set("expo-session", "expo_test_session")
	// The fixture update now carries an asset mapping, so republishing its own
	// content would be refused as identical (406); this publish must be
	// accepted, so it sends different content.
	sampleUpdatePath := filepath.Join(projectRoot, "/test/sample-exports/expo-static-layout")
	cache := cache2.GetCache()
	cacheKey := update.ComputeLastUpdateCacheKey("test-app-id", "branch-1", "1", "android", "")
	value := cache.Get(cacheKey)
	expectedValue := "{\"appId\":\"test-app-id\",\"branch\":\"branch-1\",\"runtimeVersion\":\"1\",\"updateId\":\"1674170951\",\"createdAt\":1674170951000000,\"updateUuid\":\"04b793a0-b6ab-fd4f-308c-b91d812adec2\"}"
	assert.Equal(t, expectedValue, value, "Expected a specific cache value")
	uploadRequestsInput := ComputeUploadRequestsInput(sampleUpdatePath, "android")
	uploadRequestsInputJSON, err := json.Marshal(uploadRequestsInput)
	if err != nil {
		t.Fatalf("Error marshalling uploadRequestsInput: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(uploadRequestsInputJSON))
	serveThroughRouter(w, r)
	assert.Equal(t, 200, w.Code, "Expected status code 200")
	assert.NotEmpty(t, w.Header().Get("expo-update-id"), "Expected non-empty update ID")
	value = cache.Get(cacheKey)
	assert.Equal(t, expectedValue, value, "Expected cache to be preserved after RequestUploadUrl")
}

func TestRequestUploadUrlWithInvalidExpoSession(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	os.Setenv("LOCAL_BUCKET_BASE_PATH", filepath.Join(projectRoot, "./updates"))
	q := "http://localhost:3000/test-app-id/requestUploadUrl/DO_NOT_USE?runtimeVersion=1&platform=android&commitHash=abc123"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, nil)
	r.Header.Set("expo-session", "invalid_session_token")
	sampleUpdatePath := filepath.Join(projectRoot, "/test/sample-exports/bundles-layout")
	uploadRequestsInput := ComputeUploadRequestsInput(sampleUpdatePath, "android")
	uploadRequestsInputJSON, err := json.Marshal(uploadRequestsInput)
	if err != nil {
		t.Fatalf("Error marshalling uploadRequestsInput: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(uploadRequestsInputJSON))
	serveThroughRouter(w, r)
	assert.Equal(t, 401, w.Code, "Expected status code 401")
	assert.Equal(t, "Error validating auth\n", w.Body.String(), "Expected error message")
}

func postRequestUploadUrl(t *testing.T, branch, runtimeVersion string, platform types.Platform, sampleUpdatePath string) *httptest.ResponseRecorder {
	t.Helper()
	input, err := json.Marshal(ComputeUploadRequestsInput(sampleUpdatePath, platform))
	if err != nil {
		t.Fatalf("Error marshalling upload request: %v", err)
	}
	q := fmt.Sprintf("http://localhost:3000/test-app-id/requestUploadUrl/%s?runtimeVersion=%s&platform=%s&commitHash=abc123", branch, runtimeVersion, platform)
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", q, bytes.NewReader(input))
	r.Header.Set("Authorization", "Bearer expo_test_token")
	serveThroughRouter(w, r)
	return w
}

// markUpdateChecked writes the sentinel the bucket store reads, standing in for
// markUpdateAsUploaded, which cannot run until the serve path reads from cas/.
func markUpdateChecked(t *testing.T, basePath, branch, runtimeVersion string, updateId int64) {
	t.Helper()
	sentinel := filepath.Join(basePath, "test-app-id", branch, runtimeVersion, strconv.FormatInt(updateId, 10), ".check")
	if err := os.WriteFile(sentinel, nil, 0o644); err != nil {
		t.Fatalf("Error writing .check sentinel: %v", err)
	}
}

func updateIdFromResponse(t *testing.T, w *httptest.ResponseRecorder) int64 {
	t.Helper()
	var body struct {
		UpdateId int64 `json:"updateId"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("Error decoding requestUploadUrl response: %v", err)
	}
	return body.UpdateId
}

// The stateless round trip: the asset mapping is written into
// update-metadata.json at publish and read back on the next publish, so a
// second identical run is refused without a database. Run over both export
// layouts, because nothing may infer a platform from a file name.
func TestStatelessIdenticalPublishIsRefused(t *testing.T) {
	for _, fixture := range []struct {
		name     string
		path     []string
		platform types.Platform
	}{
		{"legacy bundles layout", []string{"bundles-layout"}, "android"},
		{"expo static js layout", []string{"expo-static-layout"}, "ios"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			teardown := setup(t)
			defer teardown()
			mockExpoForRequestUploadUrlTest("staging")
			projectRoot, err := findProjectRoot()
			if err != nil {
				t.Fatalf("Error finding project root: %v", err)
			}
			basePath := filepath.Join(projectRoot, "updates")
			os.Setenv("LOCAL_BUCKET_BASE_PATH", basePath)
			sample := filepath.Join(append([]string{projectRoot, "test", "sample-exports"}, fixture.path...)...)

			first := postRequestUploadUrl(t, "DO_NOT_USE", "1", fixture.platform, sample)
			assert.Equal(t, http.StatusOK, first.Code)
			markUpdateChecked(t, basePath, "DO_NOT_USE", "1", updateIdFromResponse(t, first))

			second := postRequestUploadUrl(t, "DO_NOT_USE", "1", fixture.platform, sample)
			assert.Equal(t, http.StatusNotAcceptable, second.Code)
			assert.Contains(t, second.Body.String(), "no changes detected")
		})
	}
}

// copyExportToTemp copies an export fixture so a test can mutate one of its
// files without touching the checked-in tree.
func copyExportToTemp(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	var copyDir func(from, to string)
	copyDir = func(from, to string) {
		entries, err := os.ReadDir(from)
		if err != nil {
			t.Fatalf("Error reading %s: %v", from, err)
		}
		for _, entry := range entries {
			fromPath, toPath := filepath.Join(from, entry.Name()), filepath.Join(to, entry.Name())
			if entry.IsDir() {
				if err := os.MkdirAll(toPath, 0o755); err != nil {
					t.Fatalf("Error creating %s: %v", toPath, err)
				}
				copyDir(fromPath, toPath)
				continue
			}
			data, err := os.ReadFile(fromPath)
			if err != nil {
				t.Fatalf("Error reading %s: %v", fromPath, err)
			}
			if err := os.WriteFile(toPath, data, 0o644); err != nil {
				t.Fatalf("Error writing %s: %v", toPath, err)
			}
		}
	}
	copyDir(src, dst)
	return dst
}

// A publish that changes only a config file is a new update: expoConfig.json is
// served inside the manifest, so the fleet would otherwise never receive it.
func TestStatelessConfigOnlyPublishIsAccepted(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	basePath := filepath.Join(projectRoot, "updates")
	os.Setenv("LOCAL_BUCKET_BASE_PATH", basePath)
	sample := copyExportToTemp(t, filepath.Join(projectRoot, "test", "sample-exports", "bundles-layout"))

	first := postRequestUploadUrl(t, "DO_NOT_USE", "1", "android", sample)
	require.Equal(t, http.StatusOK, first.Code)
	markUpdateChecked(t, basePath, "DO_NOT_USE", "1", updateIdFromResponse(t, first))

	identical := postRequestUploadUrl(t, "DO_NOT_USE", "1", "android", sample)
	require.Equal(t, http.StatusNotAcceptable, identical.Code, "the very same export must still be refused")

	// Only the expo config changes; the bundle and every asset stay identical.
	configPath := filepath.Join(sample, "expoConfig.json")
	config, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, append(config, ' '), 0o644))

	configOnly := postRequestUploadUrl(t, "DO_NOT_USE", "1", "android", sample)
	assert.Equal(t, http.StatusOK, configOnly.Code, "a config-only change must not be refused as identical")
}

// A publish whose bundle differs from the checked latest goes through.
func TestStatelessDifferentPublishIsAccepted(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("Error finding project root: %v", err)
	}
	basePath := filepath.Join(projectRoot, "updates")
	os.Setenv("LOCAL_BUCKET_BASE_PATH", basePath)
	fixtures := filepath.Join(projectRoot, "test", "sample-exports")

	first := postRequestUploadUrl(t, "DO_NOT_USE", "1", "android", filepath.Join(fixtures, "bundles-layout"))
	assert.Equal(t, http.StatusOK, first.Code)
	markUpdateChecked(t, basePath, "DO_NOT_USE", "1", updateIdFromResponse(t, first))

	second := postRequestUploadUrl(t, "DO_NOT_USE", "1", "android", filepath.Join(fixtures, "expo-static-layout"))
	assert.Equal(t, http.StatusOK, second.Code)
}

func TestMarkUpdateAsUploadedTellsAStorageFailureFromAWrongBlob(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")
	projectRoot, err := findProjectRoot()
	require.NoError(t, err)
	base := filepath.Join(projectRoot, "updates")
	os.Setenv("LOCAL_BUCKET_BASE_PATH", base)
	sample := filepath.Join(projectRoot, "test", "sample-exports", "bundles-layout")

	// Local mode never stages blobs: write them where a cloud bucket would.
	upload := func() (updateDir string, staged []string, mark func() *httptest.ResponseRecorder) {
		w := postRequestUploadUrl(t, "DO_NOT_USE", "1", "android", sample)
		require.Equal(t, 200, w.Code)
		var response struct {
			UpdateId       int64                      `json:"updateId"`
			UploadRequests []bucket.FileUploadRequest `json:"uploadRequests"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		updateId := strconv.FormatInt(response.UpdateId, 10)
		updateDir = filepath.Join(base, "test-app-id", "DO_NOT_USE", "1", updateId)
		for _, request := range response.UploadRequests {
			content, err := os.ReadFile(filepath.Join(sample, request.FilePath))
			require.NoError(t, err)
			if request.FilePath == "metadata.json" || request.FilePath == "expoConfig.json" {
				key, _, _, err := bucket.ValidateUploadToken(request.Headers[bucket.LocalUploadTokenHeader])
				require.NoError(t, err)
				require.NoError(t, bucket.HandleUpload(context.Background(), "test-app-id", key, bytes.NewReader(content)))
				continue
			}
			path := filepath.Join(updateDir, ".uploads", request.Hash)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, content, 0o644))
			staged = append(staged, path)
		}
		require.NotEmpty(t, staged)
		mark = func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", "http://localhost:3000/test-app-id/markUpdateAsUploaded/DO_NOT_USE?platform=android&runtimeVersion=1&updateId="+updateId, nil)
			r.Header.Set("Authorization", "Bearer expo_test_token")
			serveThroughRouter(w, r)
			return w
		}
		return updateDir, staged, mark
	}
	published := func() *types.Update {
		lastUpdate, err := testLatestUpdate("test-app-id", "DO_NOT_USE", "1", "android")
		require.NoError(t, err)
		return lastUpdate
	}

	updateDir, staged, mark := upload()
	require.NoError(t, os.WriteFile(staged[0], []byte("other bytes"), 0o644))
	w := mark()
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "does not match its hash")
	assert.NoDirExists(t, updateDir, "an upload that is wrong is deleted")
	assert.Nil(t, published())

	// A directory in place of the staged file exists but cannot be read.
	updateDir, staged, mark = upload()
	content, err := os.ReadFile(staged[0])
	require.NoError(t, err)
	require.NoError(t, os.Remove(staged[0]))
	require.NoError(t, os.Mkdir(staged[0], 0o755))
	w = mark()
	assert.Equal(t, 500, w.Code)
	assert.FileExists(t, filepath.Join(updateDir, "metadata.json"), "the update folder is kept")
	assert.DirExists(t, filepath.Join(updateDir, ".uploads"), "and so is what was staged")
	assert.Nil(t, published())

	require.NoError(t, os.Remove(staged[0]))
	require.NoError(t, os.WriteFile(staged[0], content, 0o644))
	w = mark()
	assert.Equal(t, 200, w.Code)
	lastUpdate := published()
	require.NotNil(t, lastUpdate)
	assert.Equal(t, filepath.Base(updateDir), lastUpdate.UpdateId)
	assert.NoDirExists(t, filepath.Join(updateDir, ".uploads"))
}
