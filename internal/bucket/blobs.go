package bucket

import (
	"context"
	"fmt"
	"io"
	"strings"
	"xprem/internal/objectstore"
	"xprem/internal/types"

	"github.com/google/uuid"
)

// BlobStore is the content-addressed store: {appId}/cas/{hash}.
type BlobStore struct {
	objectStore  objectstore.Store
	localUploads bool
}

func (b *BlobStore) key(appId, hash string) (string, error) {
	if err := validateSegment("appId", appId); err != nil {
		return "", err
	}
	if err := ValidateBlobHash(hash); err != nil {
		return "", err
	}
	return BlobObjectKey(appId, hash), nil
}

func (b *BlobStore) Exists(ctx context.Context, appId, hash string) (bool, error) {
	key, err := b.key(appId, hash)
	if err != nil {
		return false, err
	}
	return b.objectStore.Exists(ctx, key)
}

func (b *BlobStore) Get(ctx context.Context, appId, hash string) (*types.BucketFile, error) {
	key, err := b.key(appId, hash)
	if err != nil {
		return nil, err
	}
	return b.objectStore.Get(ctx, key)
}

func (b *BlobStore) Put(ctx context.Context, appId, hash string, body io.Reader) error {
	key, err := b.key(appId, hash)
	if err != nil {
		return err
	}
	return b.objectStore.Put(ctx, key, body)
}

// DeleteMany returns the hashes it could not confirm deleted. The error means
// an invalid appId or hash, and that nothing was sent to the store.
func (b *BlobStore) DeleteMany(ctx context.Context, appId string, hashes []string) (map[string]error, error) {
	if parsed, err := uuid.Parse(appId); err != nil || parsed.String() != appId {
		return nil, fmt.Errorf("invalid appId: %q is not a canonical UUID", appId)
	}
	keys := make([]string, len(hashes))
	for i, hash := range hashes {
		key, err := b.key(appId, hash)
		if err != nil {
			return nil, err
		}
		keys[i] = key
	}
	failures := make(map[string]error)
	for key, err := range b.objectStore.DeleteMany(ctx, keys) {
		failures[strings.TrimPrefix(key, BlobObjectKey(appId, ""))] = err
	}
	return failures, nil
}

// PresignPut never names cas/ on a cloud store: nothing hashes the bytes until
// Promote. A local upload goes through the server, which hashes it on the way in.
func (b *BlobStore) PresignPut(ctx context.Context, update types.Update, hash string) (*objectstore.UploadRequest, error) {
	key, err := b.key(update.AppId, hash)
	if err != nil {
		return nil, err
	}
	if err := validateBranch(update.Branch); err != nil {
		return nil, err
	}
	if !b.localUploads {
		if key, err = stagedUploadKey(update, hash); err != nil {
			return nil, err
		}
	}
	return presignUpload(ctx, b.objectStore, b.localUploads, update.AppId, update.Branch, key)
}

func (b *BlobStore) Promote(ctx context.Context, update types.Update, hash string) error {
	key, err := b.key(update.AppId, hash)
	if err != nil {
		return err
	}
	staged, err := stagedUploadKey(update, hash)
	if err != nil {
		return err
	}
	return promoteUpload(ctx, b.objectStore, staged, key, hash)
}
