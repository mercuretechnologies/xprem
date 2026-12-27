package update

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"xprem/internal/bucket"
	"xprem/internal/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupLocalBucket(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("STORAGE_MODE", "local")
	t.Setenv("LOCAL_BUCKET_BASE_PATH", base)
	t.Setenv("BASE_URL", "http://localhost:3000")
	t.Setenv("JWT_SECRET", "test_jwt_secret")
	bucket.ResetBucketInstance()
	t.Cleanup(bucket.ResetBucketInstance)
	return base
}

func writeUpdateFile(t *testing.T, base string, u types.Update, name, content string) {
	t.Helper()
	path := filepath.Join(base, u.AppId, u.Branch, u.RuntimeVersion, u.UpdateId, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func writeFolderUpdate(t *testing.T, base string, u types.Update, withAsset bool) {
	t.Helper()
	metadata := types.MetadataObject{FileMetadata: types.FileMetadata{IOS: types.PlatformMetadata{
		Bundle: "bundles/ios.js",
		Assets: []types.Asset{{Path: "assets/a", Ext: "png"}},
	}}}
	raw, err := json.Marshal(metadata)
	require.NoError(t, err)
	writeUpdateFile(t, base, u, "metadata.json", string(raw))
	writeUpdateFile(t, base, u, "bundles/ios.js", "bundle")
	if withAsset {
		writeUpdateFile(t, base, u, "assets/a", "asset")
	}
}

func TestVerifyUploadedUpdate_NilMappingVerifiesTheFolder(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "100"}
	writeFolderUpdate(t, base, u, true)

	assert.NoError(t, VerifyUploadedUpdate(context.Background(), u, nil))
}

func TestVerifyUploadedUpdate_NilMappingReportsAMissingFile(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "101"}
	writeFolderUpdate(t, base, u, false)

	err := VerifyUploadedUpdate(context.Background(), u, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing file: assets/a")
}

func TestVerifyUploadedUpdate_ValidExpoConfigPasses(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "102"}
	writeFolderUpdate(t, base, u, true)
	writeUpdateFile(t, base, u, "expoConfig.json", `{"name":"demo","slug":"demo"}`)

	assert.NoError(t, VerifyUploadedUpdate(context.Background(), u, nil))
}

func TestVerifyUploadedUpdate_MalformedExpoConfigFails(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "103"}
	writeFolderUpdate(t, base, u, true)
	writeUpdateFile(t, base, u, "expoConfig.json", "{")

	err := VerifyUploadedUpdate(context.Background(), u, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid expoConfig.json")
}

func TestVerifyUploadedUpdate_MissingExpoConfigIsTolerated(t *testing.T) {
	// expoConfig.json is a later addition to the publish flow: updates that
	// predate it must keep publishing, so a missing file is not an error.
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "104"}
	writeFolderUpdate(t, base, u, true)

	assert.NoError(t, VerifyUploadedUpdate(context.Background(), u, nil))
}

func TestVerifyUploadedUpdate_TrailingExpoConfigDataFails(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "105"}
	writeFolderUpdate(t, base, u, true)
	writeUpdateFile(t, base, u, "expoConfig.json", `{"name":"demo"} garbage`)

	err := VerifyUploadedUpdate(context.Background(), u, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid expoConfig.json")
}

func TestVerifyUploadedUpdate_EmptyExpoConfigFails(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "106"}
	writeFolderUpdate(t, base, u, true)
	writeUpdateFile(t, base, u, "expoConfig.json", "")

	err := VerifyUploadedUpdate(context.Background(), u, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid expoConfig.json")
}

func blobHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func mappedUpdate(bundle, asset string) *types.UpdateAssetMapping {
	return &types.UpdateAssetMapping{
		LaunchAsset: types.ShapedAsset{Hash: blobHash(bundle)},
		Assets:      []types.ShapedAsset{{Hash: blobHash(asset)}, {Hash: blobHash(asset)}},
	}
}

func TestVerifyUploadedUpdate_StoresTheStagedBlobs(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "200"}
	writeFolderUpdate(t, base, u, false)
	writeUpdateFile(t, base, u, ".uploads/"+blobHash("bundle"), "bundle")
	writeUpdateFile(t, base, u, ".uploads/"+blobHash("asset"), "asset")

	require.NoError(t, VerifyUploadedUpdate(context.Background(), u, mappedUpdate("bundle", "asset")))
	for _, content := range []string{"bundle", "asset"} {
		stored, err := os.ReadFile(filepath.Join(base, "app", "cas", blobHash(content)))
		require.NoError(t, err)
		assert.Equal(t, content, string(stored))
	}
}

func TestVerifyUploadedUpdate_RefusesAStagedBlobThatDoesNotMatchItsHash(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "201"}
	writeFolderUpdate(t, base, u, false)
	writeUpdateFile(t, base, u, ".uploads/"+blobHash("bundle"), "bundle")
	writeUpdateFile(t, base, u, ".uploads/"+blobHash("asset"), "other bytes")

	err := VerifyUploadedUpdate(context.Background(), u, mappedUpdate("bundle", "asset"))
	require.ErrorIs(t, err, bucket.ErrBlobHashMismatch)
	assert.NoFileExists(t, filepath.Join(base, "app", "cas", blobHash("asset")))
}

func TestVerifyUploadedUpdate_ReportsABlobThatWasNotUploaded(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "202"}
	writeFolderUpdate(t, base, u, false)
	writeUpdateFile(t, base, u, ".uploads/"+blobHash("bundle"), "bundle")

	err := VerifyUploadedUpdate(context.Background(), u, mappedUpdate("bundle", "asset"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing blob "+blobHash("asset"))
}

func TestVerifyUploadedUpdate_KeepsABlobAlreadyStored(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "203"}
	writeFolderUpdate(t, base, u, false)
	for _, content := range []string{"bundle", "asset"} {
		require.NoError(t, bucket.GetBucket().BlobStore.Put(context.Background(), "app", blobHash(content), strings.NewReader(content)))
	}
	writeUpdateFile(t, base, u, ".uploads/"+blobHash("asset"), "other bytes")

	require.NoError(t, VerifyUploadedUpdate(context.Background(), u, mappedUpdate("bundle", "asset")))
	stored, err := os.ReadFile(filepath.Join(base, "app", "cas", blobHash("asset")))
	require.NoError(t, err)
	assert.Equal(t, "asset", string(stored))
}

func TestVerifyUploadedUpdate_ReportsAStorageFailureAsRetryable(t *testing.T) {
	for name, breakStorage := range map[string]func(t *testing.T, base string, u types.Update){
		// A file in place of the cas/ directory makes every lookup fail.
		"lookup": func(t *testing.T, base string, u types.Update) {
			require.NoError(t, os.WriteFile(filepath.Join(base, u.AppId, "cas"), nil, 0o644))
		},
		// A directory in place of the staged file exists but cannot be read.
		"copy": func(t *testing.T, base string, u types.Update) {
			staged := filepath.Join(base, u.AppId, u.Branch, u.RuntimeVersion, u.UpdateId, ".uploads", blobHash("asset"))
			require.NoError(t, os.Remove(staged))
			require.NoError(t, os.Mkdir(staged, 0o755))
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := setupLocalBucket(t)
			u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "204"}
			writeFolderUpdate(t, base, u, false)
			writeUpdateFile(t, base, u, ".uploads/"+blobHash("bundle"), "bundle")
			writeUpdateFile(t, base, u, ".uploads/"+blobHash("asset"), "asset")
			breakStorage(t, base, u)

			err := VerifyUploadedUpdate(context.Background(), u, mappedUpdate("bundle", "asset"))
			require.ErrorIs(t, err, ErrBlobVerificationUnavailable)
			assert.NotErrorIs(t, err, bucket.ErrBlobHashMismatch)
		})
	}
}

func TestVerifyUploadedUpdate_DoesNotCallAWrongOrMissingBlobAStorageFailure(t *testing.T) {
	base := setupLocalBucket(t)
	u := types.Update{AppId: "app", Branch: "main", RuntimeVersion: "1", UpdateId: "205"}
	writeFolderUpdate(t, base, u, false)
	writeUpdateFile(t, base, u, ".uploads/"+blobHash("bundle"), "other bytes")

	err := VerifyUploadedUpdate(context.Background(), u, mappedUpdate("bundle", "bundle"))
	require.ErrorIs(t, err, bucket.ErrBlobHashMismatch)
	assert.NotErrorIs(t, err, ErrBlobVerificationUnavailable)

	require.NoError(t, os.Remove(filepath.Join(base, u.AppId, u.Branch, u.RuntimeVersion, u.UpdateId, ".uploads", blobHash("bundle"))))
	err = VerifyUploadedUpdate(context.Background(), u, mappedUpdate("bundle", "bundle"))
	require.ErrorContains(t, err, "missing blob")
	assert.NotErrorIs(t, err, ErrBlobVerificationUnavailable)
}
