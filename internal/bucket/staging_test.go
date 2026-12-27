package bucket

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"xprem/internal/objectstore"
	"xprem/internal/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cloudBucketEnv needs no running store: presigning makes no network call.
func cloudBucketEnv(t *testing.T, mode string) {
	t.Helper()
	t.Setenv("STORAGE_MODE", mode)
	t.Setenv("BUCKET_KEY_PREFIX", "")
	t.Setenv("S3_KEY_PREFIX", "")
	switch mode {
	case "s3":
		t.Setenv("S3_BUCKET_NAME", "test-bucket")
		t.Setenv("AWS_REGION", "us-east-1")
		t.Setenv("AWS_ACCESS_KEY_ID", "test")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	case "gcs":
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		der, err := x509.MarshalPKCS8PrivateKey(key)
		require.NoError(t, err)
		credentials, err := json.Marshal(map[string]string{
			"client_email": "test@test.iam.gserviceaccount.com",
			"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		})
		require.NoError(t, err)
		t.Setenv("GCS_BUCKET_NAME", "test-bucket")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_B64", base64.StdEncoding.EncodeToString(credentials))
	case "azure":
		t.Setenv("AZURE_BLOB_CONTAINER_NAME", "test-bucket")
		t.Setenv("AZURE_STORAGE_ACCOUNT_NAME", "devstoreaccount1")
		t.Setenv("AZURE_STORAGE_ACCOUNT_KEY", "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==")
	}
	ResetBucketInstance()
	t.Cleanup(ResetBucketInstance)
}

func uploadURLKey(t *testing.T, uploadURL string) string {
	t.Helper()
	parsed, err := url.Parse(uploadURL)
	require.NoError(t, err)
	// S3 names the bucket in the host, GCS and Azure in the path.
	return strings.TrimPrefix(strings.TrimPrefix(parsed.Path, "/"), "test-bucket/")
}

func TestUploadURLsOnlyNameStagedKeys(t *testing.T) {
	for _, mode := range []string{"s3", "gcs", "azure"} {
		t.Run(mode, func(t *testing.T) {
			cloudBucketEnv(t, mode)

			requests, err := RequestUploadUrlsForFileUpdates(context.Background(), "app", "branch", "1", "100", []UploadFile{
				{Name: "metadata.json", Hash: testBlobHash, InUpdateFolder: true},
				{Name: "bundles/android.js", Hash: testBlobHash},
			})
			require.NoError(t, err)
			require.Len(t, requests, 2)
			assert.Equal(t, "app/branch/1/100/.uploads/metadata.json", uploadURLKey(t, requests[0].RequestUploadUrl))
			assert.Equal(t, "app/branch/1/100/.uploads/"+testBlobHash, uploadURLKey(t, requests[1].RequestUploadUrl))
		})
	}
}

func TestSourcemapUploadURLOnlyNamesAStagedKey(t *testing.T) {
	cloudBucketEnv(t, "azure")
	t.Setenv("DB_URL", "postgres://localhost/xprem")
	t.Setenv("UPLOAD_SOURCEMAPS", "true")
	t.Setenv("AZURE_BLOB_SOURCEMAPS_CONTAINER_NAME", "test-bucket")
	store, err := OpenSourcemapStore()
	require.NoError(t, err)

	upload, err := store.PresignPut(context.Background(), validUpdate(), testBlobHash)
	require.NoError(t, err)
	assert.Equal(t, "sourcemaps/app-1/.uploads/main/1.0/123/"+testBlobHash+".map", uploadURLKey(t, upload.URL))
}

func stageUpload(t *testing.T, b *Bucket, update types.Update, name string, content []byte) {
	t.Helper()
	key, err := stagedUploadKey(update, name)
	require.NoError(t, err)
	require.NoError(t, b.ObjectStore.Put(context.Background(), key, bytes.NewReader(content)))
}

func readBlob(t *testing.T, b *Bucket, appId, hash string) string {
	t.Helper()
	file, err := b.BlobStore.Get(context.Background(), appId, hash)
	require.NoError(t, err)
	require.NotNil(t, file)
	defer file.Reader.Close()
	body, err := io.ReadAll(file.Reader)
	require.NoError(t, err)
	return string(body)
}

func TestPromoteStoresOnlyBytesThatMatchTheirHash(t *testing.T) {
	b, dir := localBucket(t)
	ctx := context.Background()
	update := validUpdate()
	content := []byte("bundle bytes")
	hash := blobHash(content)

	assert.ErrorIs(t, b.BlobStore.Promote(ctx, update, hash), ErrUploadMissing)

	stageUpload(t, b, update, hash, []byte("other bytes"))
	require.ErrorIs(t, b.BlobStore.Promote(ctx, update, hash), ErrBlobHashMismatch)
	assert.NoDirExists(t, filepath.Join(dir, "app-1", casDir), "nothing is left in cas, not even the copy that was hashed")

	stageUpload(t, b, update, hash, content)
	require.NoError(t, b.BlobStore.Promote(ctx, update, hash))
	assert.Equal(t, "bundle bytes", readBlob(t, b, "app-1", hash))
	entries, err := os.ReadDir(filepath.Join(dir, "app-1", casDir))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the copy that was hashed is deleted")

	stageUpload(t, b, update, hash, []byte("written later"))
	assert.Equal(t, "bundle bytes", readBlob(t, b, "app-1", hash))

	require.NoError(t, b.UpdateStore.DiscardUploads(ctx, update))
	assert.NoError(t, b.BlobStore.Promote(ctx, update, hash))
}

type busyStore struct {
	objectstore.Store
	key         string
	otherWriter func()
	refused     int
}

func (s *busyStore) Copy(ctx context.Context, from, to string) error {
	if to == s.key {
		s.refused++
		s.otherWriter()
		return errors.New("a write is pending on this key")
	}
	return s.Store.Copy(ctx, from, to)
}

func TestPromoteAcceptsABlobStoredMeanwhileByAnotherUpdate(t *testing.T) {
	b, _ := localBucket(t)
	ctx := context.Background()
	update := validUpdate()
	content := []byte("an asset both platforms ship")
	hash := blobHash(content)
	final, err := b.BlobStore.key(update.AppId, hash)
	require.NoError(t, err)
	staged, err := stagedUploadKey(update, hash)
	require.NoError(t, err)
	stageUpload(t, b, update, hash, content)

	store := &busyStore{Store: b.ObjectStore, key: final, otherWriter: func() {}}
	require.Error(t, promoteUpload(ctx, store, staged, final, hash), "a refused write with nothing stored is an error")

	store.otherWriter = func() { require.NoError(t, b.BlobStore.Put(ctx, update.AppId, hash, bytes.NewReader(content))) }
	require.NoError(t, promoteUpload(ctx, store, staged, final, hash))
	assert.Equal(t, 2, store.refused)
	assert.Equal(t, string(content), readBlob(t, b, "app-1", hash))
}

type copyRecorder struct {
	objectstore.Store
	mu        sync.Mutex
	copies    int
	unbounded []string
	givesUpOn func(to string) bool
}

func (s *copyRecorder) Copy(ctx context.Context, from, to string) error {
	deadline, bounded := ctx.Deadline()
	s.mu.Lock()
	s.copies++
	if !bounded || time.Until(deadline) > copyTimeout {
		s.unbounded = append(s.unbounded, to)
	}
	s.mu.Unlock()
	if s.givesUpOn != nil && s.givesUpOn(to) {
		if err := s.Store.Put(ctx, to, strings.NewReader("a part")); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	return s.Store.Copy(ctx, from, to)
}

func TestEveryCopyOfAPublishHasADeadline(t *testing.T) {
	b, _ := localBucket(t)
	ctx := context.WithoutCancel(context.Background())
	update := validUpdate()
	store := &copyRecorder{Store: b.ObjectStore}
	blobs := &BlobStore{objectStore: store}
	updates := &UpdateStore{objectStore: store}
	content := []byte("bundle bytes")
	hash := blobHash(content)
	stageUpload(t, b, update, hash, content)
	stageUpload(t, b, update, "metadata.json", []byte("{}"))
	stageUpload(t, b, update, "expoConfig.json", []byte("{}"))

	require.NoError(t, blobs.Promote(ctx, update, hash))
	require.NoError(t, updates.AcceptUploads(ctx, update))
	_, err := updates.CreateFrom(ctx, &update, "124")
	require.NoError(t, err)

	assert.Equal(t, 6, store.copies, "two per blob, one per config file, one per file of the copied update")
	assert.Empty(t, store.unbounded)
}

func TestPromoteSurvivesACopyThatIsGivenUpOn(t *testing.T) {
	update := validUpdate()
	content := []byte("bundle bytes")
	hash := blobHash(content)
	final := BlobObjectKey(update.AppId, hash)
	for name, givesUpOn := range map[string]func(string) bool{
		"the copy to hash": func(to string) bool { return strings.HasPrefix(to, final+".pending-") },
		"the stored blob":  func(to string) bool { return to == final },
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := localBucket(t)
			ctx := context.Background()
			stageUpload(t, b, update, hash, content)
			blobs := &BlobStore{objectStore: &copyRecorder{Store: b.ObjectStore, givesUpOn: givesUpOn}}

			err := blobs.Promote(ctx, update, hash)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.NotErrorIs(t, err, ErrUploadMissing)
			assert.NotErrorIs(t, err, ErrBlobHashMismatch)
			keys, err := b.ObjectStore.List(ctx, update.AppId+"/"+casDir+"/")
			require.NoError(t, err)
			for _, key := range keys {
				assert.Equal(t, final, key, "the copy to hash is deleted")
			}

			require.NoError(t, b.BlobStore.Promote(ctx, update, hash))
			assert.Equal(t, "bundle bytes", readBlob(t, b, update.AppId, hash))
		})
	}
}

func TestSourcemapPromoteStoresOnlyBytesThatMatchTheirHash(t *testing.T) {
	dir := localUploadEnv(t)
	store := sourcemapEnv(t, dir)
	ctx := context.Background()
	update := validUpdate()
	content := []byte(`{"version":3}`)
	hash := blobHash(content)
	staged, err := store.stagedKey(update, hash)
	require.NoError(t, err)

	assert.ErrorIs(t, store.Promote(ctx, update, hash), ErrUploadMissing)

	require.NoError(t, store.objectStore.Put(ctx, staged, strings.NewReader("other bytes")))
	require.ErrorIs(t, store.Promote(ctx, update, hash), ErrBlobHashMismatch)
	exists, err := store.Exists(ctx, "app-1", hash)
	require.NoError(t, err)
	assert.False(t, exists)

	require.NoError(t, store.objectStore.Put(ctx, staged, bytes.NewReader(content)))
	require.NoError(t, store.Promote(ctx, update, hash))
	written, err := os.ReadFile(filepath.Join(dir, sourcemapsDir, "app-1", hash+".map"))
	require.NoError(t, err)
	assert.Equal(t, content, written)
	entries, err := os.ReadDir(filepath.Join(dir, sourcemapsDir, "app-1"))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "neither the staged map nor the copy that was hashed is left")
}

func TestAcceptUploadsMovesTheConfigFilesOnly(t *testing.T) {
	b, dir := localBucket(t)
	ctx := context.Background()
	update := validUpdate()
	folder := filepath.Join(dir, "app-1", "main", "1.0", "123")
	stageUpload(t, b, update, "metadata.json", []byte(`{"version":0}`))
	stageUpload(t, b, update, "expoConfig.json", []byte(`{"name":"demo"}`))
	stageUpload(t, b, update, ".check", []byte(".check"))
	stageUpload(t, b, update, "update-metadata.json", []byte(`{"platform":"ios"}`))

	require.NoError(t, b.UpdateStore.AcceptUploads(ctx, update))
	metadata, err := os.ReadFile(filepath.Join(folder, "metadata.json"))
	require.NoError(t, err)
	assert.Equal(t, `{"version":0}`, string(metadata))
	assert.FileExists(t, filepath.Join(folder, "expoConfig.json"))
	assert.NoFileExists(t, filepath.Join(folder, ".check"))
	assert.NoFileExists(t, filepath.Join(folder, "update-metadata.json"))

	_, err = b.UpdateStore.CreateFrom(ctx, &update, "300")
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(dir, "app-1", "main", "1.0", "300", "metadata.json"))
	assert.NoDirExists(t, filepath.Join(dir, "app-1", "main", "1.0", "300", uploadsDir))

	require.NoError(t, b.UpdateStore.DiscardUploads(ctx, update))
	assert.NoDirExists(t, filepath.Join(folder, uploadsDir))
	assert.FileExists(t, filepath.Join(folder, "metadata.json"))
}
