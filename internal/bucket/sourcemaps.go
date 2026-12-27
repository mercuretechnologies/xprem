package bucket

import (
	"context"
	"errors"
	"io"
	"log"
	"xprem/config"
	"xprem/internal/objectstore"
	"xprem/internal/types"
)

var sourcemapsLocationEnv = map[objectstore.Mode]string{
	objectstore.ModeS3:    "S3_BUCKET_SOURCEMAPS_NAME",
	objectstore.ModeGCS:   "GCS_BUCKET_SOURCEMAPS_NAME",
	objectstore.ModeAzure: "AZURE_BLOB_SOURCEMAPS_CONTAINER_NAME",
	objectstore.ModeLocal: "LOCAL_SOURCEMAPS_BASE_PATH",
}

// SourcemapStore holds the source maps of published bundles at
// sourcemaps/{appId}/{hash}.map, under the bucket key prefix. Its location
// may be the updates one without taking a name from any app's branches.
type SourcemapStore struct {
	objectStore   objectstore.Store
	localUploads  bool
	sharesUpdates bool
}

// SharesUpdatesLocation reports whether the maps live in the updates bucket.
func (s *SourcemapStore) SharesUpdatesLocation() bool {
	return s.sharesUpdates
}

// OpenSourcemapStore opens the store UPLOAD_SOURCEMAPS points at; nil when the
// feature is off.
func OpenSourcemapStore() (*SourcemapStore, error) {
	if !config.IsSourcemapUploadEnabled() {
		return nil, nil
	}
	mode := objectstore.ResolveMode()
	objectStore, sharesUpdates, err := objectstore.OpenFeatureStore(sourcemapsLocationEnv, true)
	if err != nil {
		return nil, err
	}
	if sharesUpdates {
		kind := objectstore.LocationKind(mode)
		log.Printf("WARNING: source maps share the updates %s (%s). They embed the app's source code: this %s must not be publicly readable", kind, sourcemapsLocationEnv[mode], kind)
	}
	return &SourcemapStore{
		objectStore:   objectstore.WithPrefix(objectStore, ResolveKeyPrefix()),
		localUploads:  mode == objectstore.ModeLocal,
		sharesUpdates: sharesUpdates,
	}, nil
}

func (s *SourcemapStore) key(appId, hash string) (string, error) {
	if err := validateSegment("appId", appId); err != nil {
		return "", err
	}
	if err := ValidateBlobHash(hash); err != nil {
		return "", err
	}
	return SourcemapObjectKey(appId, hash), nil
}

// indexKey is the map's index, sourcemaps/{appId}/{hash}.map.idx.
func (s *SourcemapStore) indexKey(appId, hash string) (string, error) {
	key, err := s.key(appId, hash)
	if err != nil {
		return "", err
	}
	return key + ".idx", nil
}

func (s *SourcemapStore) Exists(ctx context.Context, appId, hash string) (bool, error) {
	key, err := s.key(appId, hash)
	if err != nil {
		return false, err
	}
	return s.objectStore.Exists(ctx, key)
}

// Get returns nil, nil when the store holds no map with that hash.
func (s *SourcemapStore) Get(ctx context.Context, appId, hash string) (*types.BucketFile, error) {
	key, err := s.key(appId, hash)
	if err != nil {
		return nil, err
	}
	return s.objectStore.Get(ctx, key)
}

func (s *SourcemapStore) IndexExists(ctx context.Context, appId, hash string) (bool, error) {
	key, err := s.indexKey(appId, hash)
	if err != nil {
		return false, err
	}
	return s.objectStore.Exists(ctx, key)
}

// GetIndex returns nil, nil when the map has no index yet.
func (s *SourcemapStore) GetIndex(ctx context.Context, appId, hash string) (*types.BucketFile, error) {
	key, err := s.indexKey(appId, hash)
	if err != nil {
		return nil, err
	}
	return s.objectStore.Get(ctx, key)
}

func (s *SourcemapStore) PutIndex(ctx context.Context, appId, hash string, body io.Reader) error {
	key, err := s.indexKey(appId, hash)
	if err != nil {
		return err
	}
	return s.objectStore.Put(ctx, key, body)
}

// Put stores a source map, refusing bytes that do not hash to hash.
func (s *SourcemapStore) Put(ctx context.Context, appId, hash string, body io.Reader) error {
	key, err := s.key(appId, hash)
	if err != nil {
		return err
	}
	return s.objectStore.Put(ctx, key, newHashCheckedReader(body, hash))
}

func (s *SourcemapStore) stagedKey(update types.Update, hash string) (string, error) {
	if err := validateUpdate(&update); err != nil {
		return "", err
	}
	if err := ValidateBlobHash(hash); err != nil {
		return "", err
	}
	return sourcemapsDir + "/" + update.AppId + "/" + uploadsDir + "/" + update.Branch + "/" + update.RuntimeVersion + "/" + update.UpdateId + "/" + hash + ".map", nil
}

func (s *SourcemapStore) PresignPut(ctx context.Context, update types.Update, hash string) (*objectstore.UploadRequest, error) {
	key, err := s.key(update.AppId, hash)
	if err != nil {
		return nil, err
	}
	if err := validateBranch(update.Branch); err != nil {
		return nil, err
	}
	if !s.localUploads {
		if key, err = s.stagedKey(update, hash); err != nil {
			return nil, err
		}
	}
	return presignUpload(ctx, s.objectStore, s.localUploads, update.AppId, update.Branch, key)
}

func (s *SourcemapStore) Promote(ctx context.Context, update types.Update, hash string) error {
	key, err := s.key(update.AppId, hash)
	if err != nil {
		return err
	}
	staged, err := s.stagedKey(update, hash)
	if err != nil {
		return err
	}
	err = promoteUpload(ctx, s.objectStore, staged, key, hash)
	if err == nil || errors.Is(err, ErrBlobHashMismatch) {
		_ = s.objectStore.Delete(ctx, staged)
	}
	return err
}
