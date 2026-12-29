package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"mime/multipart"
	"net/http"
	"path"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"
	"xprem/internal/auditlog"
	"xprem/internal/bucket"
	"xprem/internal/cache"
	"xprem/internal/crypto"
	"xprem/internal/dashboard"
	"xprem/internal/database"
	"xprem/internal/objectstore"
	"xprem/internal/repository"
	"xprem/internal/types"
	update2 "xprem/internal/update"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

var (
	ErrInvalidUpdate      = errors.New("invalid update")
	ErrNoChangesDetected  = errors.New("no changes detected in the update from the previous one")
	ErrInvalidStorageMode = errors.New("the configured storage engine does not support local uploads")
	ErrInvalidToken       = errors.New("the provided upload token is invalid or expired")
	ErrTokenAppMismatch   = errors.New("upload token does not match the requested application context")
	ErrUploadFailed       = errors.New("failed to write upload file stream to destination storage")
	ErrUploadHashMismatch = errors.New("uploaded file does not match its hash")
	// ErrSourcemapVerificationUnavailable preserves the upload while the map
	// store or its metadata cannot be checked. The caller can retry finalization.
	ErrSourcemapVerificationUnavailable = errors.New("source map verification is temporarily unavailable")
	// ErrActiveRolloutBlocksPublish refuses any publish, republish or rollback on a
	// (branch, runtime version) that has an active per-update rollout.
	ErrActiveRolloutBlocksPublish = errors.New("a progressive rollout is active on this branch and runtime version; finish or revert it from the dashboard first")
	// ErrRolloutSuperseded refuses activation of a rollout update superseded by a
	// newer checked update on the same (branch, runtime version, platform).
	ErrRolloutSuperseded = errors.New("another update was published on this branch while this one was uploading; the rollout was not started, republish to retry")
	// ErrPublishGroupNotFound refuses a group operation whose target has no
	// checked member on this branch and runtime version.
	ErrPublishGroupNotFound = errors.New("no published updates found for this publish group on this branch and runtime version")
	// ErrLaunchAssetRequired refuses a publish whose file list names no bundle,
	// or names several: neither can produce a manifest.
	ErrLaunchAssetRequired = errors.New("expected exactly one launch asset in the file list")
)

type ProcessUpdateParams struct {
	RequestID      string
	AppID          string
	BranchName     string
	Platform       types.Platform
	RuntimeVersion string
	UpdateID       string
}

type RequestLocalFileUploadParams struct {
	RequestID  string
	AppID      string
	Token      string
	TokenAppID string
	Key        string
	Body       multipart.File
}

// FileRole is what a published file is to the update. Only the launch asset
// and the assets end up in the manifest; the config files are stored and
// served as-is.
type FileRole string

const (
	FileRoleLaunch FileRole = "launch"
	FileRoleAsset  FileRole = "asset"
	FileRoleConfig FileRole = "config"
)

// FileUploadItem is one file of one platform's publish. Key and Ext are the
// manifest data the CLI already computed; the server derives contentType and
// fileExtension from Ext so a single mime table decides them.
type FileUploadItem struct {
	Path string   `json:"path"`
	Hash string   `json:"hash"`
	Key  string   `json:"key,omitempty"`
	Ext  string   `json:"ext,omitempty"`
	Role FileRole `json:"role"`
}

// SourcemapUploadItem is the launch asset's source map, sent beside the file
// list: only its path and hash matter, it has no place in the manifest.
type SourcemapUploadItem struct {
	Path string `json:"path"`
	Hash string `json:"hash"`
}

// assetMapping is the manifest half of the file list: the roles the CLI stamped
// on each file are what says which platform's bundle this is, so nothing has to
// be inferred from a file name.
func assetMapping(files []FileUploadItem) (*types.UpdateAssetMapping, error) {
	mapping := types.UpdateAssetMapping{Assets: []types.ShapedAsset{}}
	launchAssets := 0
	for _, file := range files {
		switch file.Role {
		case FileRoleLaunch:
			mapping.LaunchAsset = shapeAsset(file, true)
			launchAssets++
		case FileRoleAsset:
			mapping.Assets = append(mapping.Assets, shapeAsset(file, false))
		case FileRoleConfig:
			mapping.ConfigFiles = append(mapping.ConfigFiles, types.ConfigFile{Path: file.Path, Hash: file.Hash})
		}
	}
	if launchAssets != 1 {
		return nil, fmt.Errorf("%w: got %d", ErrLaunchAssetRequired, launchAssets)
	}
	return &mapping, nil
}

func shapeAsset(file FileUploadItem, isLaunchAsset bool) types.ShapedAsset {
	extension := file.Ext
	if isLaunchAsset {
		extension = "bundle"
	}
	return types.ShapedAsset{
		Hash:          file.Hash,
		Key:           file.Key,
		FileExtension: "." + extension,
		ContentType:   update2.AssetContentType(file.Ext, isLaunchAsset),
	}
}

type RequestUploadURLParams struct {
	RequestID      string
	AppID          string
	BranchName     string
	Platform       types.Platform
	CommitHash     string
	RuntimeVersion string
	// Files is one platform's publish: its launch asset, its assets, and the
	// config files. Never the other platform's.
	Files []FileUploadItem
	// Sourcemap is the launch asset's source map, when the export has one.
	// Ignored unless the server stores source maps.
	Sourcemap *SourcemapUploadItem
	Message   string
	// Non-nil publishes the update as a progressive rollout served to this share
	// of devices (1-99).
	RolloutPercentage *int
	// Non-nil groups this update row with the other per-platform rows of the same
	// eoas run. Control-plane only: the bucket repository ignores it.
	PublishGroupID *string
}

type RequestUploadURLResponse struct {
	UpdateID       int64
	UploadRequests []bucket.FileUploadRequest
}

type DeploymentService struct {
	branchService *BranchService
	updateService *UpdateService
	updateRepo    UpdateRepository
	bsDiffService *BsDiffService
	blobStore     BlobStore
	updateStore   UpdateStore
	// sourcemapStore is nil unless UPLOAD_SOURCEMAPS is on.
	sourcemapStore SourcemapStore
	// sourcemapIndexer is nil unless the enterprise index job is wired.
	sourcemapIndexer SourcemapIndexer
	// onAuditEvent is nil in community edition, where publishes, rollbacks and
	// republishes leave no events.
	onAuditEvent auditlog.RecordFunc
}

// SetSourcemapStore turns on source map uploads.
func (s *DeploymentService) SetSourcemapStore(store SourcemapStore) {
	s.sourcemapStore = store
}

// SourcemapIndexer schedules the index of an update's source map.
type SourcemapIndexer interface {
	ScheduleIndex(ctx context.Context, update types.Update, hash string) error
}

// SetSourcemapIndexer plugs the index job seam.
func (s *DeploymentService) SetSourcemapIndexer(indexer SourcemapIndexer) {
	s.sourcemapIndexer = indexer
}

// SetOnAuditEvent plugs the audit emission seam. Nil-safe.
func (s *DeploymentService) SetOnAuditEvent(record auditlog.RecordFunc) {
	s.onAuditEvent = record
}

// recordDeliveryEvent reports one delivery action on an update that just went live.
func (s *DeploymentService) recordDeliveryEvent(ctx context.Context, action auditlog.Action, update types.Update, metadata map[string]any) {
	if s.onAuditEvent == nil {
		return
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["branch"] = update.Branch
	metadata["runtime_version"] = update.RuntimeVersion
	recordManagementEvent(ctx, s.onAuditEvent, auditlog.Event{
		Action:        action,
		TargetType:    "update",
		TargetID:      update.UpdateId,
		TargetDisplay: update.UpdateId,
		AppID:         update.AppId,
		Metadata:      metadata,
	})
}

func NewDeploymentService(branchService *BranchService, updateService *UpdateService, updateRepo UpdateRepository, blobStore BlobStore, updateStore UpdateStore, bsDiffService *BsDiffService) *DeploymentService {
	return &DeploymentService{
		branchService: branchService,
		updateService: updateService,
		updateRepo:    updateRepo,
		bsDiffService: bsDiffService,
		blobStore:     blobStore,
		updateStore:   updateStore,
	}
}

// ProcessUploadedUpdate verifies and publishes an uploaded update, and returns
// its manifest id (the value expo-updates exposes as Updates.updateId).
func (s *DeploymentService) ProcessUploadedUpdate(ctx context.Context, params ProcessUpdateParams) (string, error) {
	// Once started, publishing runs to the end even if the CLI disconnects.
	ctx = context.WithoutCancel(ctx)
	updateUUID, err := s.verifyAndPublishUploadedUpdate(ctx, params)
	if err == nil {
		return updateUUID, nil
	}
	// Deleting the branch meanwhile can fail any step, each with its own error.
	remainingUpdate, lookupErr := s.updateRepo.GetUpdate(ctx, params.AppID, params.BranchName, params.RuntimeVersion, params.UpdateID)
	if lookupErr == nil && remainingUpdate == nil {
		return "", &repository.ErrResourceNotFound{Resource: "update", Identifier: params.UpdateID}
	}
	return "", err
}

func (s *DeploymentService) verifyAndPublishUploadedUpdate(ctx context.Context, params ProcessUpdateParams) (string, error) {
	// Read before the upsert, which would bring a branch deleted during the
	// upload back, empty.
	currentUpdate, err := s.updateRepo.GetUpdate(ctx, params.AppID, params.BranchName, params.RuntimeVersion, params.UpdateID)
	if err != nil {
		log.Printf("[RequestID: %s] Error getting update: %v", params.RequestID, err)
		return "", err
	}
	if currentUpdate == nil {
		return "", &repository.ErrResourceNotFound{Resource: "update", Identifier: params.UpdateID}
	}

	err = s.branchService.UpsertBranchAndRuntimeVersion(ctx, params.AppID, params.BranchName, params.RuntimeVersion)
	if err != nil {
		log.Printf("[RequestID: %s] Error upserting branch and runtime version: %v", params.RequestID, err)
		return "", err
	}

	// Upload URLs can outlive the publish: a published update takes nothing more.
	published, err := s.updateRepo.IsUpdateValid(ctx, *currentUpdate)
	if err != nil {
		log.Printf("[RequestID: %s] Error reading the update state: %v", params.RequestID, err)
		return "", err
	}
	if !published {
		if err := s.updateStore.AcceptUploads(ctx, *currentUpdate); err != nil {
			log.Printf("[RequestID: %s] Error accepting the uploaded config files: %v", params.RequestID, err)
			return "", err
		}
	}

	mapping, err := s.updateRepo.GetUpdateAssetMapping(ctx, *currentUpdate)
	if err != nil {
		log.Printf("[RequestID: %s] Error getting asset mapping: %v", params.RequestID, err)
		return "", err
	}
	errorVerify := update2.VerifyUploadedUpdate(ctx, *currentUpdate, mapping)
	var sourcemapHash *string
	if errorVerify == nil {
		sourcemapHash, errorVerify = s.verifySourcemapUploaded(ctx, *currentUpdate)
	}
	if errorVerify != nil {
		if errors.Is(errorVerify, update2.ErrInvalidExpoConfig) {
			// Malformed content: fail the publish and clear the folder so a
			// re-publish starts from a clean slate.
			log.Printf("[RequestID: %s] Invalid expoConfig.json, deleting folder...", params.RequestID)
			if err := s.updateStore.Delete(ctx, params.AppID, params.BranchName, params.RuntimeVersion, params.UpdateID); err != nil {
				log.Printf("[RequestID: %s] Error deleting update folder: %v", params.RequestID, err)
			} else {
				log.Printf("[RequestID: %s] Invalid expoConfig.json, folder deleted", params.RequestID)
			}
			return "", fmt.Errorf("%w: %s", ErrInvalidUpdate, errorVerify)
		}
		if errors.Is(errorVerify, update2.ErrExpoConfigUnreadable) || errors.Is(errorVerify, update2.ErrBlobVerificationUnavailable) || errors.Is(errorVerify, ErrSourcemapVerificationUnavailable) {
			// A transient storage/read failure must not destroy the uploaded
			// files: surface it as a retryable error and keep the folder.
			log.Printf("[RequestID: %s] Update verification unavailable, keeping folder: %v", params.RequestID, errorVerify)
			return "", errorVerify
		}
		log.Printf("[RequestID: %s] Invalid update, deleting folder...", params.RequestID)
		err := s.updateStore.Delete(ctx, params.AppID, params.BranchName, params.RuntimeVersion, params.UpdateID)
		if err != nil {
			log.Printf("[RequestID: %s] Error deleting update folder: %v", params.RequestID, err)
		} else {
			log.Printf("[RequestID: %s] Invalid update, folder deleted", params.RequestID)
		}
		return "", fmt.Errorf("%w: %s", ErrInvalidUpdate, errorVerify)
	}

	updateUUID, err := s.MarkUpdateAsChecked(ctx, *currentUpdate, types.NormalUpdate)
	if err != nil {
		log.Printf("[RequestID: %s] Error marking update as checked: %v", params.RequestID, err)
		return "", err
	}
	if err := s.updateStore.DiscardUploads(ctx, *currentUpdate); err != nil {
		log.Printf("[RequestID: %s] Error deleting the staged uploads: %v", params.RequestID, err)
	}
	s.scheduleSourcemapIndex(ctx, *currentUpdate, sourcemapHash)
	log.Printf("[RequestID: %s] Update marked as checked", params.RequestID)
	s.recordDeliveryEvent(ctx, auditlog.ActionUpdatePublished, *currentUpdate,
		map[string]any{"platform": string(params.Platform)})
	return updateUUID, nil
}

// verifySourcemapUploaded is the update's source map hash, nil without one. It
// stores the staged map when the store does not hold it yet.
func (s *DeploymentService) verifySourcemapUploaded(ctx context.Context, update types.Update) (*string, error) {
	hash, err := s.updateRepo.GetUpdateSourcemapHash(ctx, update)
	if err != nil {
		return nil, fmt.Errorf("%w: reading source map metadata: %w", ErrSourcemapVerificationUnavailable, err)
	}
	if hash == nil {
		return nil, nil
	}
	if s.sourcemapStore == nil {
		return nil, fmt.Errorf("sourcemap %s declared but sourcemap uploads are disabled", *hash)
	}
	exists, err := s.sourcemapStore.Exists(ctx, update.AppId, *hash)
	if err != nil {
		return nil, fmt.Errorf("%w: checking sourcemap %s: %w", ErrSourcemapVerificationUnavailable, *hash, err)
	}
	if exists {
		return hash, nil
	}
	err = s.sourcemapStore.Promote(ctx, update, *hash)
	if errors.Is(err, bucket.ErrUploadMissing) {
		return nil, fmt.Errorf("missing sourcemap %s in update", *hash)
	}
	if errors.Is(err, bucket.ErrBlobHashMismatch) {
		return nil, fmt.Errorf("sourcemap %s: %w", *hash, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: storing sourcemap %s: %w", ErrSourcemapVerificationUnavailable, *hash, err)
	}
	return hash, nil
}

// scheduleSourcemapIndex is best effort: the update is live with or without
// its index.
func (s *DeploymentService) scheduleSourcemapIndex(ctx context.Context, update types.Update, hash *string) {
	if hash == nil || s.sourcemapIndexer == nil {
		return
	}
	if err := s.sourcemapIndexer.ScheduleIndex(ctx, update, *hash); err != nil {
		log.Printf("[sourcemap] scheduling the index of update %s: %v", update.UpdateId, err)
	}
}

func getUpdateUUIDFromMetadata(ctx context.Context, update types.Update) string {
	metadata, err := update2.GetMetadata(ctx, update)
	if err != nil {
		return ""
	}
	updateUUID := crypto.ConvertSHA256HashToUUID(metadata.ID)
	return updateUUID
}

// MarkUpdateAsChecked publishes the update and returns its manifest id, empty
// for a rollback.
func (s *DeploymentService) MarkUpdateAsChecked(ctx context.Context, update types.Update, updateType types.UpdateType) (string, error) {
	cache := cache.GetCache()
	branchesCacheKey := dashboard.ComputeGetBranchesCacheKey(update.AppId)
	channelsCacheKey := dashboard.ComputeGetChannelsCacheKey(update.AppId)
	runTimeVersionsCacheKey := dashboard.ComputeGetRuntimeVersionsCacheKey(update.AppId, update.Branch)
	storedMetadata, err := s.updateRepo.RetrieveUpdateStoredMetadata(ctx, update)
	if err != nil || storedMetadata == nil {
		return "", err
	}
	var updateUUID string
	if updateType == types.NormalUpdate {
		// Rollbacks have no stored metadata to derive a UUID from.
		updateUUID = getUpdateUUIDFromMetadata(ctx, update)
		err = s.updateRepo.StoreUpdateUUIDInMetadata(ctx, update, updateUUID)
		if err != nil {
			return "", err
		}
	}
	// Must happen before the cache invalidation below, or a concurrent
	// /manifest request could re-cache the stale previous update.
	err = s.updateRepo.MarkUpdateAsChecked(ctx, update)
	if err != nil {
		if database.IsUniqueViolation(err) {
			return "", ErrActiveRolloutBlocksPublish
		}
		if errors.Is(err, repository.ErrPublishBlockedByActiveRollout) {
			return "", ErrActiveRolloutBlocksPublish
		}
		if errors.Is(err, repository.ErrRolloutSupersededByNewerUpdate) {
			return "", ErrRolloutSuperseded
		}
		return "", err
	}
	ForgetLastUpdate(update.AppId, update.Branch, update.RuntimeVersion, storedMetadata.Platform)
	cacheKeys := []string{
		branchesCacheKey,
		channelsCacheKey,
		runTimeVersionsCacheKey,
	}
	for _, cacheKey := range cacheKeys {
		cache.Delete(cacheKey)
	}
	go PreWarmManifestCache(s.updateService, update.AppId, update.Branch, update.RuntimeVersion, types.PlatformIOS)
	go PreWarmManifestCache(s.updateService, update.AppId, update.Branch, update.RuntimeVersion, types.PlatformAndroid)
	// No-op unless the checked update activated a per-update rollout.
	go PreWarmControlManifest(s.updateService, update.AppId, update.Branch, update.RuntimeVersion, types.PlatformIOS)
	go PreWarmControlManifest(s.updateService, update.AppId, update.Branch, update.RuntimeVersion, types.PlatformAndroid)
	if updateType == types.NormalUpdate && s.bsDiffService != nil {
		go func(update types.Update, platform types.Platform) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if _, err := s.bsDiffService.ComputeBSDiffForPreviousUpdates(ctx, &update, updateUUID, platform); err != nil {
				log.Printf("[bsdiff] scheduling patches for update %s: %v", update.UpdateId, err)
			}
		}(update, storedMetadata.Platform)
	}
	return updateUUID, nil
}

func (s *DeploymentService) RequestUploadLocalFile(ctx context.Context, params RequestLocalFileUploadParams) error {
	storageMode := objectstore.ResolveMode()
	if storageMode != objectstore.ModeLocal {
		log.Printf("[RequestID: %s] Invalid storage mode: %s", params.RequestID, storageMode)
		return ErrInvalidStorageMode
	}

	// The token claim must match the app id on the URL, or a token leaked from
	// AppA could be replayed to write into AppB's bucket tree.
	if params.TokenAppID != params.AppID {
		log.Printf("[RequestID: %s] Token appId mismatch: token=%q url=%q", params.RequestID, params.TokenAppID, params.AppID)
		return ErrTokenAppMismatch
	}

	if err := s.handleLocalUpload(ctx, params); err != nil {
		log.Printf("[RequestID: %s] Error handling upload file: %v", params.RequestID, err)
		if errors.Is(err, bucket.ErrBlobHashMismatch) {
			return ErrUploadHashMismatch
		}
		return ErrUploadFailed
	}
	return nil
}

// handleLocalUpload writes a local upload to the store its key belongs to.
func (s *DeploymentService) handleLocalUpload(ctx context.Context, params RequestLocalFileUploadParams) error {
	hash, isSourcemap := bucket.SourcemapKeyHash(params.Key, params.AppID)
	if !isSourcemap {
		return bucket.HandleUpload(ctx, params.AppID, params.Key, params.Body)
	}
	if s.sourcemapStore == nil {
		return fmt.Errorf("sourcemap uploads are disabled")
	}
	return s.sourcemapStore.Put(ctx, params.AppID, hash, params.Body)
}

// requestSourcemapUpload records the source map on the update and hands back
// the request that uploads it; nil when the store already holds it.
func (s *DeploymentService) requestSourcemapUpload(ctx context.Context, params RequestUploadURLParams, update types.Update) (*bucket.FileUploadRequest, error) {
	sourcemap := *params.Sourcemap
	if err := s.updateRepo.StoreUpdateSourcemapHash(ctx, update, sourcemap.Hash); err != nil {
		return nil, err
	}
	exists, err := s.sourcemapStore.Exists(ctx, params.AppID, sourcemap.Hash)
	if err != nil {
		return nil, err
	}
	if exists {
		log.Printf("[RequestID: %s] Reusing sourcemap %s already stored", params.RequestID, sourcemap.Hash)
		return nil, nil
	}
	upload, err := s.sourcemapStore.PresignPut(ctx, update, sourcemap.Hash)
	if err != nil {
		return nil, err
	}
	return &bucket.FileUploadRequest{
		RequestUploadUrl: upload.URL,
		FileName:         path.Base(sourcemap.Path),
		FilePath:         sourcemap.Path,
		OriginalFileName: sourcemap.Path,
		Hash:             sourcemap.Hash,
		Headers:          upload.Headers,
	}, nil
}

// uploadFiles translates the publish's file list for the storage layer: only
// the config files stay in the update folder.
func uploadFiles(files []FileUploadItem) []bucket.UploadFile {
	out := make([]bucket.UploadFile, 0, len(files))
	for _, file := range files {
		out = append(out, bucket.UploadFile{
			Name:           file.Path,
			Hash:           file.Hash,
			InUpdateFolder: file.Role == FileRoleConfig,
		})
	}
	return out
}

// dedupExistingUploadAssets returns the hashes whose blob is already in cas, so
// the caller can skip requesting an upload for them. Any failure falls back to
// uploading: the returned set just omits the hash.
func (s *DeploymentService) dedupExistingUploadAssets(ctx context.Context, appId, requestID string, files []bucket.UploadFile) map[string]struct{} {
	var mu sync.Mutex
	storedBlobs := make(map[string]struct{})
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	// The list repeats assets shared by both platforms; check each once.
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if file.InUpdateFolder {
			continue
		}
		if _, alreadySeen := seen[file.Hash]; alreadySeen {
			continue
		}
		seen[file.Hash] = struct{}{}
		g.Go(func() error {
			exists, err := s.blobStore.Exists(ctx, appId, file.Hash)
			if err != nil {
				log.Printf("[RequestID: %s] Error while checking if blob exists, uploading %s: %v", requestID, file.Name, err)
				return nil
			}
			if exists {
				mu.Lock()
				storedBlobs[file.Hash] = struct{}{}
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()
	return storedBlobs
}

// isIdenticalToLatest reports whether this publish would re-ship the content the
// branch already serves for the platform. A store that cannot answer never
// blocks the publish.
func (s *DeploymentService) isIdenticalToLatest(ctx context.Context, params RequestUploadURLParams, incoming *types.UpdateAssetMapping) bool {
	// Straight to the repo: refusing a publish over a stale cached envelope
	// would block re-shipping the previous good build after a bad one.
	latest, err := s.updateRepo.GetLatestUpdate(ctx, params.AppID, params.BranchName, params.RuntimeVersion, params.Platform)
	if err != nil {
		log.Printf("[RequestID: %s] Warning: GetLatestUpdate returned error, skipping identical check: %v", params.RequestID, err)
		return false
	}
	if latest == nil {
		return false
	}
	stored, err := s.updateRepo.GetUpdateAssetMapping(ctx, *latest)
	if err != nil {
		log.Printf("[RequestID: %s] Warning: GetUpdateAssetMapping returned error, skipping identical check: %v", params.RequestID, err)
		return false
	}
	return update2.AreUpdatesIdentical(stored, incoming)
}

func (s *DeploymentService) RequestUploadURLs(ctx context.Context, params RequestUploadURLParams) (*RequestUploadURLResponse, error) {
	err := s.branchService.UpsertBranchAndRuntimeVersion(ctx, params.AppID, params.BranchName, params.RuntimeVersion)
	if err != nil {
		log.Printf("[RequestID: %s] Error upserting branch and runtime version: %v", params.RequestID, err)
		return nil, err
	}

	hasActiveRollout, err := s.updateRepo.HasActiveRolloutUpdate(ctx, params.AppID, params.BranchName, params.RuntimeVersion)
	if err != nil {
		log.Printf("[RequestID: %s] Error checking active rollout state: %v", params.RequestID, err)
		return nil, err
	}
	if hasActiveRollout {
		log.Printf("[RequestID: %s] Publish blocked: active rollout on branch %s (runtime version %s)", params.RequestID, params.BranchName, params.RuntimeVersion)
		return nil, ErrActiveRolloutBlocksPublish
	}

	// Refused here rather than at markUpdateAsUploaded, where the same publish
	// would die on the missing bundle after the CLI uploaded everything.
	mapping, err := assetMapping(params.Files)
	if err != nil {
		log.Printf("[RequestID: %s] %v", params.RequestID, err)
		return nil, err
	}
	if s.isIdenticalToLatest(ctx, params, mapping) {
		log.Printf("[RequestID: %s] Updates are identical, refusing upload", params.RequestID)
		return nil, ErrNoChangesDetected
	}

	updateId := update2.GenerateUpdateTimestamp(params.Platform)

	var newUpdate *types.Update
	if params.RolloutPercentage != nil {
		newUpdate, err = s.updateRepo.CreateUpdateWithRollout(
			ctx,
			params.AppID,
			updateId,
			params.BranchName,
			params.RuntimeVersion,
			params.Platform,
			params.CommitHash,
			params.Message,
			*params.RolloutPercentage,
			params.PublishGroupID,
		)
	} else {
		newUpdate, err = s.updateRepo.CreateUpdate(
			ctx,
			params.AppID,
			updateId,
			params.BranchName,
			params.RuntimeVersion,
			params.Platform,
			params.CommitHash,
			params.Message,
			params.PublishGroupID,
		)
	}
	if err != nil {
		log.Printf("[RequestID: %s] Error uploading file update metadata: %v", params.RequestID, err)
		return nil, err
	}
	if newUpdate == nil {
		log.Printf("[RequestID: %s] Error creating update record: no update returned", params.RequestID)
		return nil, fmt.Errorf("failed to create update record: no update returned")
	}
	// Stored before the blobs it names exist. Every reader of a mapping goes
	// through GetLatestUpdate, which only ever answers a checked update, so an
	// abandoned publish leaves a mapping nobody can reach.
	if err := s.updateRepo.StoreUpdateAssetMapping(ctx, *newUpdate, mapping); err != nil {
		log.Printf("[RequestID: %s] Error storing update asset mapping: %v", params.RequestID, err)
		return nil, err
	}

	// Looked for only now that the mapping is stored: a blob an update names is
	// never deleted, so one found here is still there at publish.
	files := uploadFiles(params.Files)
	storedBlobs := s.dedupExistingUploadAssets(ctx, params.AppID, params.RequestID, files)
	if len(storedBlobs) > 0 {
		log.Printf("[RequestID: %s] Reusing %d blobs already in cas", params.RequestID, len(storedBlobs))
		files = slices.DeleteFunc(files, func(file bucket.UploadFile) bool {
			_, stored := storedBlobs[file.Hash]
			return stored && !file.InUpdateFolder
		})
	}

	updateRequests, err := bucket.RequestUploadUrlsForFileUpdates(
		ctx,
		params.AppID,
		params.BranchName,
		params.RuntimeVersion,
		update2.ConvertUpdateTimestampToString(updateId),
		files,
	)
	if err != nil {
		log.Printf("[RequestID: %s] Error requesting upload urls: %v", params.RequestID, err)
		return nil, err
	}

	if params.Sourcemap != nil && s.sourcemapStore != nil {
		sourcemapRequest, err := s.requestSourcemapUpload(ctx, params, *newUpdate)
		if err != nil {
			log.Printf("[RequestID: %s] Error requesting sourcemap upload: %v", params.RequestID, err)
			return nil, err
		}
		if sourcemapRequest != nil {
			updateRequests = append(updateRequests, *sourcemapRequest)
		}
	}
	updateIdInt, _ := strconv.ParseInt(newUpdate.UpdateId, 10, 64)

	return &RequestUploadURLResponse{
		UpdateID:       updateIdInt,
		UploadRequests: updateRequests,
	}, nil
}

func (s *DeploymentService) CreateRollback(ctx context.Context, appId string, platform types.Platform, commitHash, runtimeVersion, branchName, message string) (*types.Update, error) {
	hasActiveRollout, err := s.updateRepo.HasActiveRolloutUpdate(ctx, appId, branchName, runtimeVersion)
	if err != nil {
		return nil, err
	}
	if hasActiveRollout {
		return nil, ErrActiveRolloutBlocksPublish
	}
	rollback, err := s.createRollbackInternal(ctx, appId, platform, commitHash, runtimeVersion, branchName, message)
	if err != nil {
		return nil, err
	}
	metadata := map[string]any{"platform": string(platform), "commit_hash": commitHash}
	if message != "" {
		metadata["message"] = message
	}
	s.recordDeliveryEvent(ctx, auditlog.ActionUpdateRollback, *rollback, metadata)
	return rollback, nil
}

// RepublishUpdateByID republishes a single update the caller names by id only,
// reading its platform and commit hash back from the stored update rather than
// from the request.
func (s *DeploymentService) RepublishUpdateByID(ctx context.Context, appId, branchName, runtimeVersion, updateId string) (*types.Update, error) {
	// A nil result (not an error) means the update wasn't found; a non-nil
	// error is always infrastructure and travels unwrapped as a 500.
	previousUpdate, err := s.updateRepo.GetUpdate(ctx, appId, branchName, runtimeVersion, updateId)
	if err != nil {
		return nil, fmt.Errorf("failed to read the update to republish: %w", err)
	}
	if previousUpdate == nil {
		return nil, &RepublishError{Status: http.StatusNotFound, Message: "No update found"}
	}
	metadata, err := s.updateRepo.RetrieveUpdateStoredMetadata(ctx, *previousUpdate)
	if err != nil {
		return nil, fmt.Errorf("failed to read the stored metadata of the update to republish: %w", err)
	}
	if metadata == nil {
		return nil, &RepublishError{Status: http.StatusNotFound, Message: "No stored metadata found for update"}
	}
	return s.RepublishUpdate(ctx, previousUpdate, metadata.Platform, metadata.CommitHash, nil)
}

// GroupOperationResult carries the outcome of a publish-group-wide republish:
// the server-minted group shared by the created rows, and the rows themselves.
type GroupOperationResult struct {
	PublishGroup string
	Updates      []types.Update
}

// RepublishPublishGroup republishes every member of one publish group, each on
// its own platform, under a new server-minted group.
func (s *DeploymentService) RepublishPublishGroup(ctx context.Context, appId, branchName, runtimeVersion, publishGroup string) (*GroupOperationResult, error) {
	members, err := s.updateRepo.GetUpdatesByPublishGroup(ctx, appId, branchName, runtimeVersion, publishGroup)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, ErrPublishGroupNotFound
	}
	result := &GroupOperationResult{PublishGroup: uuid.NewString()}
	for _, member := range members {
		previousUpdate := &types.Update{
			AppId:          appId,
			Branch:         branchName,
			RuntimeVersion: runtimeVersion,
			UpdateId:       member.UpdateId,
		}
		newUpdate, err := s.RepublishUpdate(ctx, previousUpdate, member.Platform, member.CommitHash, &result.PublishGroup)
		if err != nil {
			return nil, fmt.Errorf("republish of platform %s failed: %w", member.Platform, err)
		}
		result.Updates = append(result.Updates, *newUpdate)
	}
	return result, nil
}

// createRollbackInternal is CreateRollback without the active-rollout guard; the
// guard-free path exists for RolloutService, whose revert legitimately writes while
// the rollout is still active.
func (s *DeploymentService) createRollbackInternal(ctx context.Context, appId string, platform types.Platform, commitHash, runtimeVersion, branchName, message string) (*types.Update, error) {
	updateId := update2.GenerateUpdateTimestamp(platform)
	rollback, err := s.updateRepo.CreateRollback(ctx, appId, updateId, branchName, runtimeVersion, platform, commitHash, message)
	if err != nil {
		return nil, err
	}
	if rollback == nil {
		return nil, fmt.Errorf("failed to create rollback: no update returned")
	}
	_, err = s.MarkUpdateAsChecked(ctx, *rollback, types.Rollback)
	if err != nil {
		return nil, err
	}
	return rollback, nil
}

// RepublishError rejects a republish request because the source update is
// unusable: missing, a rollback, incomplete, or built for another platform.
// It carries the HTTP status the handler should surface.
type RepublishError struct {
	Status  int
	Message string
}

func (e *RepublishError) Error() string { return e.Message }

func (s *DeploymentService) RepublishUpdate(ctx context.Context, previousUpdate *types.Update, platform types.Platform, commitHash string, publishGroup *string) (*types.Update, error) {
	hasActiveRollout, err := s.updateRepo.HasActiveRolloutUpdate(ctx, previousUpdate.AppId, previousUpdate.Branch, previousUpdate.RuntimeVersion)
	if err != nil {
		return nil, err
	}
	if hasActiveRollout {
		return nil, ErrActiveRolloutBlocksPublish
	}
	newUpdate, err := s.republishUpdateInternal(ctx, previousUpdate, platform, commitHash, publishGroup)
	if err != nil {
		return nil, err
	}
	s.recordDeliveryEvent(ctx, auditlog.ActionUpdateRepublished, *newUpdate,
		map[string]any{"platform": string(platform), "source_update_id": previousUpdate.UpdateId})
	return newUpdate, nil
}

// republishUpdateInternal is RepublishUpdate without the active-rollout guard.
func (s *DeploymentService) republishUpdateInternal(ctx context.Context, previousUpdate *types.Update, platform types.Platform, commitHash string, publishGroup *string) (*types.Update, error) {
	existing, err := s.updateRepo.GetUpdate(ctx, previousUpdate.AppId, previousUpdate.Branch, previousUpdate.RuntimeVersion, previousUpdate.UpdateId)
	if err != nil {
		return nil, &RepublishError{Status: http.StatusBadRequest, Message: "Error getting update"}
	}
	if existing == nil {
		return nil, &RepublishError{Status: http.StatusNotFound, Message: "No update found"}
	}
	updateType, err := s.updateRepo.GetUpdateType(ctx, *existing)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve update type: %w", err)
	}
	if updateType != types.NormalUpdate {
		return nil, &RepublishError{Status: http.StatusBadRequest, Message: "Update type is not normal update"}
	}
	valid, err := s.updateRepo.IsUpdateValid(ctx, *existing)
	if err != nil {
		return nil, fmt.Errorf("failed to check update validity: %w", err)
	}
	if !valid {
		return nil, &RepublishError{Status: http.StatusBadRequest, Message: "Update is not valid"}
	}
	metadata, err := s.updateRepo.RetrieveUpdateStoredMetadata(ctx, *existing)
	if err != nil {
		return nil, &RepublishError{Status: http.StatusInternalServerError, Message: "Error retrieving update commit hash and platform"}
	}
	if metadata == nil {
		return nil, &RepublishError{Status: http.StatusNotFound, Message: "No stored metadata found for update"}
	}
	if metadata.Platform != platform {
		return nil, &RepublishError{Status: http.StatusBadRequest, Message: "Update platform mismatch"}
	}
	sourcemapHash, err := s.updateRepo.GetUpdateSourcemapHash(ctx, *existing)
	if err != nil {
		return nil, fmt.Errorf("failed to read the source update sourcemap: %w", err)
	}

	updateId := update2.GenerateUpdateTimestamp(platform)
	_, err = s.updateStore.CreateFrom(ctx, previousUpdate, update2.ConvertUpdateTimestampToString(updateId))
	if err != nil {
		return nil, err
	}
	newUpdate, err := s.updateRepo.CreateUpdate(ctx, previousUpdate.AppId, updateId, previousUpdate.Branch, previousUpdate.RuntimeVersion, platform, commitHash, "", publishGroup)
	if err != nil {
		return nil, err
	}
	// Shared blobs are not copied with the update folder. Preserve their mapping
	// before publishing the new update; legacy updates have no mapping to copy.
	copied, err := s.updateRepo.CopyUpdateAssetMapping(ctx, *existing, *newUpdate)
	if err != nil {
		return nil, fmt.Errorf("failed to store the republished update asset mapping: %w", err)
	}
	if !copied {
		return nil, &RepublishError{Status: http.StatusNotFound, Message: "No update found"}
	}
	if sourcemapHash != nil {
		if err := s.updateRepo.StoreUpdateSourcemapHash(ctx, *newUpdate, *sourcemapHash); err != nil {
			return nil, fmt.Errorf("failed to store the republished update sourcemap: %w", err)
		}
	}
	_, err = s.MarkUpdateAsChecked(ctx, *newUpdate, types.NormalUpdate)
	if err != nil {
		return nil, err
	}
	s.scheduleSourcemapIndex(ctx, *newUpdate, sourcemapHash)
	return newUpdate, nil
}
