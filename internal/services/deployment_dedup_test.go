package services

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"xprem/internal/bucket"
	"xprem/internal/repository"
	"xprem/internal/types"
	update2 "xprem/internal/update"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newDedupTestHarness wires the rollout harness fakes to the real local bucket,
// which dedup needs to answer whether a blob is already in cas/.
func newDedupTestHarness(t *testing.T) (*DeploymentService, *rolloutTestHarness) {
	t.Helper()
	t.Setenv("STORAGE_MODE", "local")
	t.Setenv("BASE_URL", "http://localhost:3000")
	t.Setenv("JWT_SECRET", "test_jwt_secret")

	h := newRolloutTestHarness(t)
	b := bucket.GetBucket()
	svc := NewDeploymentService(
		NewBranchService(fakeBranchRepo{}, h.channelRepo, h.updateRepo, h.rolloutRepo, fakeUpdateStore{}, fakePatchStore{}),
		h.updateService,
		h.updateRepo,
		b.BlobStore,
		b.UpdateStore,
		NewBSDiffService(b.BlobStore, b.PatchStore, nil, h.updateService, h.updateRepo, nil),
	)
	return svc, h
}

func storeBlob(t *testing.T, appId string, file FileUploadItem) {
	t.Helper()
	require.NoError(t, bucket.GetBucket().BlobStore.Put(context.Background(), appId, file.Hash, strings.NewReader(file.Path)))
}

func requestedFilePaths(resp *RequestUploadURLResponse) []string {
	paths := make([]string, 0, len(resp.UploadRequests))
	for _, request := range resp.UploadRequests {
		paths = append(paths, request.FilePath)
	}
	return paths
}

func TestRequestUploadURLs_SkipsBlobsAlreadyStored(t *testing.T) {
	svc, h := newDedupTestHarness(t)
	ctx := context.Background()

	files := hashedUploads("metadata.json", "assets/unchanged", "assets/new")
	storeBlob(t, h.appId, files[2])

	resp, err := svc.RequestUploadURLs(ctx, RequestUploadURLParams{
		RequestID:      "test",
		AppID:          h.appId,
		BranchName:     "main",
		Platform:       "ios",
		RuntimeVersion: "1",
		Files:          files,
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{launchAssetPath, "metadata.json", "assets/new"}, requestedFilePaths(resp))
}

type observedBlobStore struct {
	fakeBlobStore
	onLookup func()
}

func (s observedBlobStore) Exists(ctx context.Context, appId, hash string) (bool, error) {
	s.onLookup()
	return s.fakeBlobStore.Exists(ctx, appId, hash)
}

func TestRequestUploadURLs_StoresTheMappingBeforeLookingForItsBlobs(t *testing.T) {
	svc, h := newDedupTestHarness(t)
	var lookups atomic.Int32
	svc.blobStore = observedBlobStore{onLookup: func() {
		lookups.Add(1)
		h.updateRepo.mu.Lock()
		defer h.updateRepo.mu.Unlock()
		assert.True(t, slices.ContainsFunc(h.updateRepo.rows, func(row *fakeStoredUpdate) bool { return row.assetMapping != nil }))
	}}

	_, err := svc.RequestUploadURLs(context.Background(), publishParams(h, hashedUploads("metadata.json", "assets/a")))

	require.NoError(t, err)
	assert.Positive(t, lookups.Load())
}

// The cas folder is per app, not per branch or platform: a blob uploaded by an
// ios publish is not uploaded again by an android one on another branch.
func TestRequestUploadURLs_DedupIsAppWide(t *testing.T) {
	svc, h := newDedupTestHarness(t)
	ctx := context.Background()

	shared := hashedUpload("assets/shared")
	storeBlob(t, h.appId, shared)

	resp, err := svc.RequestUploadURLs(ctx, RequestUploadURLParams{
		RequestID:      "test",
		AppID:          h.appId,
		BranchName:     "other",
		Platform:       "android",
		RuntimeVersion: "1",
		Files:          append(hashedUploads("metadata.json"), shared),
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{launchAssetPath, "metadata.json"}, requestedFilePaths(resp))
}

func TestRequestUploadURLs_FirstPublishSkipsDedup(t *testing.T) {
	svc, h := newDedupTestHarness(t)
	ctx := context.Background()

	resp, err := svc.RequestUploadURLs(ctx, RequestUploadURLParams{
		RequestID:      "test",
		AppID:          h.appId,
		BranchName:     "main",
		Platform:       "ios",
		RuntimeVersion: "1",
		Files:          hashedUploads("metadata.json", "assets/aaa"),
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{launchAssetPath, "metadata.json", "assets/aaa"}, requestedFilePaths(resp))
}

func TestRequestUploadURLs_SkipsAStoredBlobListedUnderARepeatedPath(t *testing.T) {
	svc, h := newDedupTestHarness(t)
	ctx := context.Background()

	stored := hashedUpload("assets/stored")
	storeBlob(t, h.appId, stored)
	repeated := stored
	repeated.Path = "assets/new"

	params := publishParams(h, append(hashedUploads("metadata.json", "assets/new"), repeated))
	params.BranchName = "preview"
	resp, err := svc.RequestUploadURLs(ctx, params)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{launchAssetPath, "metadata.json", "assets/new"}, requestedFilePaths(resp))
	for _, request := range resp.UploadRequests {
		assert.NotEqual(t, stored.Hash, request.Hash)
	}
}

func TestProcessUploadedUpdate_ALateUploadDoesNotChangeThePublishedUpdate(t *testing.T) {
	svc, h := newDedupTestHarness(t)
	ctx := context.Background()

	params := publishParams(h, publishFiles(launchAssetPath))
	resp, err := svc.RequestUploadURLs(ctx, params)
	require.NoError(t, err)
	content := map[string]string{
		"metadata.json":   `{"version":0,"bundler":"metro","fileMetadata":{"ios":{"bundle":"bundles/launch.hbc","assets":[]}}}`,
		"expoConfig.json": `{"name":"published"}`,
		launchAssetPath:   launchAssetPath,
	}
	upload := func(path, body string) {
		t.Helper()
		for _, request := range resp.UploadRequests {
			if request.FilePath != path {
				continue
			}
			key, _, _, err := bucket.ValidateUploadToken(request.Headers[bucket.LocalUploadTokenHeader])
			require.NoError(t, err)
			require.NoError(t, bucket.HandleUpload(ctx, h.appId, key, strings.NewReader(body)))
			return
		}
		t.Fatalf("no upload request for %s", path)
	}
	for path, body := range content {
		upload(path, body)
	}
	update, err := h.updateRepo.GetUpdate(ctx, h.appId, "main", "1", strconv.FormatInt(resp.UpdateID, 10))
	require.NoError(t, err)
	process := ProcessUpdateParams{AppID: h.appId, BranchName: "main", RuntimeVersion: "1", UpdateID: update.UpdateId, Platform: types.PlatformIOS}
	_, err = svc.ProcessUploadedUpdate(ctx, process)
	require.NoError(t, err)

	upload("expoConfig.json", `{"name":"changed after the publish"}`)
	published, err := update2.GetExpoConfig(ctx, *update)
	require.NoError(t, err)
	assert.JSONEq(t, `{"name":"published"}`, string(published))

	_, err = svc.ProcessUploadedUpdate(ctx, process)
	require.NoError(t, err)
	published, err = update2.GetExpoConfig(ctx, *update)
	require.NoError(t, err)
	assert.JSONEq(t, `{"name":"published"}`, string(published))
}

type undeletableUpdateStore struct{ *bucket.UpdateStore }

func (undeletableUpdateStore) Delete(context.Context, string, string, string, string) error {
	return errors.New("AccessDenied")
}

func TestProcessUploadedUpdate_SaysWhyAnUpdateIsInvalidWhenItsFolderCannotBeDeleted(t *testing.T) {
	svc, h := newDedupTestHarness(t)
	svc.updateStore = undeletableUpdateStore{bucket.GetBucket().UpdateStore}
	resp, err := svc.RequestUploadURLs(context.Background(), publishParams(h, publishFiles(launchAssetPath)))
	require.NoError(t, err)

	_, err = svc.ProcessUploadedUpdate(context.Background(), ProcessUpdateParams{
		AppID: h.appId, BranchName: "main", RuntimeVersion: "1", UpdateID: strconv.FormatInt(resp.UpdateID, 10), Platform: types.PlatformIOS,
	})

	require.ErrorIs(t, err, ErrInvalidUpdate)
}

type upsertRecordingBranchRepo struct {
	fakeBranchRepo
	upserted []string
}

func (r *upsertRecordingBranchRepo) UpsertBranchAndRuntimeVersion(_ context.Context, _, branchName, _ string) error {
	r.upserted = append(r.upserted, branchName)
	return nil
}

func TestProcessUploadedUpdate_DoesNotRecreateABranchDeletedDuringTheUpload(t *testing.T) {
	svc, h := newDedupTestHarness(t)
	branchRepo := &upsertRecordingBranchRepo{}
	svc.branchService.branchRepo = branchRepo

	_, err := svc.ProcessUploadedUpdate(context.Background(), ProcessUpdateParams{
		AppID: h.appId, BranchName: "deleted", RuntimeVersion: "1", UpdateID: "100", Platform: types.PlatformIOS,
	})

	var notFound *repository.ErrResourceNotFound
	require.ErrorAs(t, err, &notFound)
	assert.Empty(t, branchRepo.upserted)
}

type branchDeletedDuringAcceptUpdateStore struct {
	*bucket.UpdateStore
	updateRepo *fakeUpdateRepo
}

func (s branchDeletedDuringAcceptUpdateStore) AcceptUploads(context.Context, types.Update) error {
	s.updateRepo.mu.Lock()
	defer s.updateRepo.mu.Unlock()
	s.updateRepo.rows = nil
	return errors.New("NoSuchKey")
}

func TestProcessUploadedUpdate_ReportsTheUpdateMissingWhenItsBranchIsDeletedMeanwhile(t *testing.T) {
	svc, h := newDedupTestHarness(t)
	svc.updateStore = branchDeletedDuringAcceptUpdateStore{bucket.GetBucket().UpdateStore, h.updateRepo}
	resp, err := svc.RequestUploadURLs(context.Background(), publishParams(h, publishFiles(launchAssetPath)))
	require.NoError(t, err)

	_, err = svc.ProcessUploadedUpdate(context.Background(), ProcessUpdateParams{
		AppID: h.appId, BranchName: "main", RuntimeVersion: "1", UpdateID: strconv.FormatInt(resp.UpdateID, 10), Platform: types.PlatformIOS,
	})

	var notFound *repository.ErrResourceNotFound
	require.ErrorAs(t, err, &notFound)
}
