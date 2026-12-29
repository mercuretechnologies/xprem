package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"
	"xprem/config"
	"xprem/internal/bucket"
	cache2 "xprem/internal/cache"
	"xprem/internal/crypto"
	"xprem/internal/types"
	"xprem/internal/version"

	"golang.org/x/sync/errgroup"
)

var ErrUpdateMetadataMissing = errors.New("metadata.json missing from storage")

func GetUpdateCheckStatus(ctx context.Context, update types.Update) time.Time {
	resolvedBucket := bucket.GetBucket()
	file, err := resolvedBucket.UpdateStore.GetFile(ctx, update, ".check")
	if err != nil {
		return time.Time{}
	}
	if file == nil {
		return time.Time{}
	}
	defer file.Reader.Close()
	return file.CreatedAt.UTC()
}

// ImmutableCacheTTLSeconds bounds the entries whose keyed content never
// changes (a published update is immutable): the TTL only reclaims storage.
const ImmutableCacheTTLSeconds = 7 * 24 * 3600

func ComputeLastUpdateCacheKey(appId string, branch string, runtimeVersion string, platform types.Platform, generation string) string {
	return cache2.Key("lastUpdate", version.Version, appId, branch, runtimeVersion, string(platform), generation)
}

func ComputeMetadataCacheKey(appId string, branch string, runtimeVersion string, updateId string) string {
	return cache2.Key("metadata", version.Version, appId, branch, runtimeVersion, updateId)
}

func ComputeManifestResponseCacheKey(appId string, branch string, runtimeVersion string, updateId string, platform types.Platform) string {
	return cache2.Key("manifest-response", version.Version, appId, branch, runtimeVersion, updateId, string(platform))
}

func ComputeManifestAssetCacheKey(appId string, update types.Update, assetPath string) string {
	return cache2.Key("asset", version.Version, appId, update.Branch, update.RuntimeVersion, update.UpdateId, assetPath)
}

// ErrInvalidExpoConfig marks an expoConfig.json whose *content* is invalid.
// Storage or read failures are deliberately NOT wrapped with this sentinel:
// the publish path treats them as transient instead of deleting the folder.
var ErrInvalidExpoConfig = errors.New("invalid expoConfig.json")

// ErrExpoConfigUnreadable marks a transient storage/read failure while
// reading expoConfig.json: the folder must survive it so a re-publish can
// retry instead of silently losing the uploaded files.
var ErrExpoConfigUnreadable = errors.New("expoConfig.json could not be read")

// ErrBlobVerificationUnavailable marks a storage failure, not a bad upload: the
// folder must be kept so the CLI can retry.
var ErrBlobVerificationUnavailable = errors.New("blob verification is temporarily unavailable")

// VerifyUploadedUpdate reports whether every file the update announces actually
// made it to storage, and stores the blobs it staged once they match their
// hash. mapping is nil for an update published before the files moved to cas/,
// whose assets are then looked for in the update folder.
func VerifyUploadedUpdate(ctx context.Context, update types.Update, mapping *types.UpdateAssetMapping) error {
	metadata, errMetadata := GetMetadata(ctx, update)
	if errMetadata != nil {
		return errMetadata
	}
	if metadata.MetadataJSON.FileMetadata.IOS.Bundle == "" && metadata.MetadataJSON.FileMetadata.Android.Bundle == "" {
		return fmt.Errorf("missing bundle path in metadata")
	}
	// Fail fast on a malformed expoConfig.json: a publish with one would
	// otherwise succeed and then 500 every device poll that follows.
	if _, errConfig := GetExpoConfig(ctx, update); errConfig != nil {
		return errConfig
	}
	if mapping == nil {
		return verifyFolderUploaded(ctx, update, metadata)
	}
	return verifyBlobsUploaded(ctx, update, mapping)
}

func verifyFolderUploaded(ctx context.Context, update types.Update, metadata types.UpdateMetadata) error {
	var files []string
	for _, platformMetadata := range []types.PlatformMetadata{metadata.MetadataJSON.FileMetadata.IOS, metadata.MetadataJSON.FileMetadata.Android} {
		if platformMetadata.Bundle == "" {
			continue
		}
		files = append(files, platformMetadata.Bundle)
		for _, asset := range platformMetadata.Assets {
			files = append(files, asset.Path)
		}
	}
	resolvedBucket := bucket.GetBucket()
	for _, file := range files {
		f, err := resolvedBucket.UpdateStore.GetFile(ctx, update, file)
		if err != nil {
			return fmt.Errorf("checking file %s: %w", file, err)
		}
		if f == nil {
			return fmt.Errorf("missing file: %s in update", file)
		}
		f.Reader.Close()
	}
	return nil
}

const blobVerifyConcurrency = 16

func verifyBlobsUploaded(ctx context.Context, update types.Update, mapping *types.UpdateAssetMapping) error {
	blobStore := bucket.GetBucket().BlobStore
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(blobVerifyConcurrency)
	seen := make(map[string]struct{}, len(mapping.Assets)+1)
	for _, asset := range append([]types.ShapedAsset{mapping.LaunchAsset}, mapping.Assets...) {
		if _, alreadySeen := seen[asset.Hash]; alreadySeen {
			continue
		}
		seen[asset.Hash] = struct{}{}
		g.Go(func() error {
			exists, err := blobStore.Exists(ctx, update.AppId, asset.Hash)
			if err != nil {
				return fmt.Errorf("%w: checking blob %s: %w", ErrBlobVerificationUnavailable, asset.Hash, err)
			}
			if exists {
				return nil
			}
			err = blobStore.Promote(ctx, update, asset.Hash)
			switch {
			case err == nil:
				return nil
			case errors.Is(err, bucket.ErrUploadMissing):
				return fmt.Errorf("missing blob %s in update", asset.Hash)
			case errors.Is(err, bucket.ErrBlobHashMismatch):
				return fmt.Errorf("storing blob %s: %w", asset.Hash, err)
			default:
				return fmt.Errorf("%w: storing blob %s: %w", ErrBlobVerificationUnavailable, asset.Hash, err)
			}
		})
	}
	return g.Wait()
}

// AreUpdatesIdentical reports whether an incoming publish carries exactly the
// content the stored update already serves. Both mappings are per-platform, so
// no file has to be attributed to a platform here.
func AreUpdatesIdentical(stored, incoming *types.UpdateAssetMapping) bool {
	if stored == nil || incoming == nil {
		return false
	}
	if stored.LaunchAsset.Hash == "" || stored.LaunchAsset.Hash != incoming.LaunchAsset.Hash {
		return false
	}
	if len(stored.Assets) != len(incoming.Assets) {
		return false
	}
	// Counted, not a set: two assets can share a hash (identical content at two paths).
	storedHashes := make(map[string]int, len(stored.Assets))
	for _, asset := range stored.Assets {
		storedHashes[asset.Hash]++
	}
	for _, asset := range incoming.Assets {
		if storedHashes[asset.Hash] == 0 {
			return false
		}
		storedHashes[asset.Hash]--
	}
	return sameConfigFiles(stored.ConfigFiles, incoming.ConfigFiles)
}

func sameConfigFiles(stored, incoming []types.ConfigFile) bool {
	if len(stored) != len(incoming) {
		return false
	}
	storedByPath := make(map[string]string, len(stored))
	for _, file := range stored {
		storedByPath[file.Path] = file.Hash
	}
	for _, file := range incoming {
		hash, ok := storedByPath[file.Path]
		if !ok || hash != file.Hash {
			return false
		}
	}
	return true
}

func GetExpoConfig(ctx context.Context, update types.Update) (json.RawMessage, error) {
	resolvedBucket := bucket.GetBucket()
	resp, err := resolvedBucket.UpdateStore.GetFile(ctx, update, "expoConfig.json")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrExpoConfigUnreadable, err)
	}
	if resp == nil {
		// Return empty JSON if the file is not found
		return json.RawMessage("{}"), nil
	}
	defer resp.Reader.Close()
	decoder := json.NewDecoder(resp.Reader)
	var expoConfig json.RawMessage
	if err := decoder.Decode(&expoConfig); err != nil {
		return nil, classifyExpoConfigError(err)
	}
	// Reject anything after the first JSON value: the publish flow writes a
	// single document, and trailing data would otherwise be served as-is.
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("%w: trailing content after the JSON document", ErrInvalidExpoConfig)
		}
		return nil, classifyExpoConfigError(err)
	}
	return expoConfig, nil
}

// classifyExpoConfigError tells a decode failure of expoConfig.json apart:
// json.Decoder returns *json.SyntaxError for malformed content and passes
// reader failures through untouched, so only the former is invalid content;
// anything else (including an empty file) is treated as unreadable.
func classifyExpoConfigError(err error) error {
	var syntaxErr *json.SyntaxError
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &syntaxErr) {
		return fmt.Errorf("%w: %w", ErrInvalidExpoConfig, err)
	}
	return fmt.Errorf("%w: %w", ErrExpoConfigUnreadable, err)
}

func GetMetadata(ctx context.Context, update types.Update) (types.UpdateMetadata, error) {
	metadataCacheKey := ComputeMetadataCacheKey(update.AppId, update.Branch, update.RuntimeVersion, update.UpdateId)
	metadataCache := cache2.GetCache()
	if metadata, ok := cache2.GetJSON[types.UpdateMetadata](metadataCache, metadataCacheKey); ok {
		return metadata, nil
	}
	resolvedBucket := bucket.GetBucket()
	file, errFile := resolvedBucket.UpdateStore.GetFile(ctx, update, "metadata.json")
	if errFile != nil {
		return types.UpdateMetadata{}, errFile
	}
	if file == nil {
		return types.UpdateMetadata{}, fmt.Errorf("%w for update %s/%s/%s/%s", ErrUpdateMetadataMissing, update.AppId, update.Branch, update.RuntimeVersion, update.UpdateId)
	}
	createdAt := file.CreatedAt
	var metadata types.UpdateMetadata
	var metadataJson types.MetadataObject
	err := json.NewDecoder(file.Reader).Decode(&metadataJson)
	defer file.Reader.Close()
	if err != nil {
		fmt.Println("error decoding metadata json:", err)
		return types.UpdateMetadata{}, err
	}

	metadata.CreatedAt = createdAt.UTC().Format("2006-01-02T15:04:05.000Z")
	metadata.MetadataJSON = metadataJson
	stringifiedMetadata, err := json.Marshal(metadata.MetadataJSON)
	if err != nil {
		return types.UpdateMetadata{}, err
	}
	hashInput := fmt.Sprintf("%s::%s::%s::%s", string(stringifiedMetadata), update.UpdateId, update.Branch, update.RuntimeVersion)
	id, errHash := crypto.CreateHash([]byte(hashInput), "sha256", "hex")

	if errHash != nil {
		return types.UpdateMetadata{}, errHash
	}
	fingerPrintHash := fmt.Sprintf("%s::%s::%s", string(stringifiedMetadata), update.Branch, update.RuntimeVersion)
	fingerprint, errHash := crypto.CreateHash([]byte(fingerPrintHash), "sha256", "hex")
	if errHash != nil {
		return types.UpdateMetadata{}, errHash
	}
	metadata.ID = id
	metadata.Fingerprint = fingerprint
	metadataTTL := ImmutableCacheTTLSeconds
	cache2.SetJSON(metadataCache, metadataCacheKey, metadata, &metadataTTL)
	return metadata, nil
}

func BuildFinalManifestAssetUrlURL(baseURL, assetFilePath, runtimeVersion string, platform types.Platform, branch, updateId string) (string, error) {
	parsedURL, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base URL: %w", err)
	}
	query := url.Values{}
	query.Set("asset", assetFilePath)
	query.Set("runtimeVersion", runtimeVersion)
	query.Set("platform", string(platform))
	query.Set("branch", branch)
	// Pins the asset to the exact update the manifest came from, so rollout
	// clients on a non-latest update fetch from the right folder (control-plane
	// asset resolution validates and honors it; stateless mode ignores it).
	query.Set("updateId", updateId)
	parsedURL.RawQuery = query.Encode()
	return parsedURL.String(), nil
}

// BuildBlobAssetURL addresses an asset by its content, for updates whose files
// live in cas/ and have no path any more. ext carries "bundle" for the launch
// asset, the same convention shapeAsset uses, so the serving side can rebuild
// the content type from the one mime table.
func BuildBlobAssetURL(baseURL, hash, fileExtension string, platform types.Platform) (string, error) {
	parsedURL, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base URL: %w", err)
	}
	query := url.Values{}
	query.Set("h", hash)
	query.Set("ext", strings.TrimPrefix(fileExtension, "."))
	query.Set("platform", string(platform))
	parsedURL.RawQuery = query.Encode()
	return parsedURL.String(), nil
}

func GetAssetEndpoint() string {
	return config.BaseURL() + "/assets"
}

func shapeManifestAsset(ctx context.Context, update types.Update, asset *types.Asset, isLaunchAsset bool, platform types.Platform) (types.ManifestAsset, error) {
	cacheKey := ComputeManifestAssetCacheKey(update.AppId, update, asset.Path)
	assetCache := cache2.GetCache()
	if manifestAsset, ok := cache2.GetJSON[types.ManifestAsset](assetCache, cacheKey); ok {
		return manifestAsset, nil
	}
	resolvedBucket := bucket.GetBucket()
	assetFilePath := asset.Path
	assetFile, errAssetFile := resolvedBucket.UpdateStore.GetFile(ctx, update, asset.Path)
	if errAssetFile != nil {
		return types.ManifestAsset{}, errAssetFile
	}
	if assetFile == nil {
		return types.ManifestAsset{}, fmt.Errorf("asset file not found: %s", asset.Path)
	}

	defer assetFile.Reader.Close()
	byteAsset, errAsset := io.ReadAll(assetFile.Reader)
	if errAsset != nil {
		return types.ManifestAsset{}, errAsset
	}
	assetHash, errHash := crypto.CreateHash(byteAsset, "sha256", "base64")
	if errHash != nil {
		return types.ManifestAsset{}, errHash
	}
	urlEncodedHash := crypto.GetBase64URLEncoding(assetHash)
	key, errKey := crypto.CreateHash(byteAsset, "md5", "hex")
	if errKey != nil {
		return types.ManifestAsset{}, errKey
	}

	keyExtensionSuffix := asset.Ext
	if isLaunchAsset {
		keyExtensionSuffix = "bundle"
	}
	keyExtensionSuffix = "." + keyExtensionSuffix
	contentType := AssetContentType(asset.Ext, isLaunchAsset)
	finalUrl, errUrl := BuildFinalManifestAssetUrlURL(GetAssetEndpoint(), assetFilePath, update.RuntimeVersion, platform, update.Branch, update.UpdateId)
	if errUrl != nil {
		return types.ManifestAsset{}, errUrl
	}
	manifestAsset := types.ManifestAsset{
		Hash:          urlEncodedHash,
		Key:           key,
		FileExtension: keyExtensionSuffix,
		ContentType:   contentType,
		Url:           finalUrl,
	}
	assetTTL := ImmutableCacheTTLSeconds
	cache2.SetJSON(assetCache, cacheKey, manifestAsset, &assetTTL)
	return manifestAsset, nil
}

func computeManifestMetadata(update types.Update) json.RawMessage {
	metadataMap := map[string]string{
		"branch": update.Branch,
	}

	metadataBytes, err := json.Marshal(metadataMap)
	if err != nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(metadataBytes)
}

// manifestAssets shapes the platform's assets and launch asset, from the stored
// mapping when the update has one, and by reading the update folder when it does
// not.
func manifestAssets(
	ctx context.Context,
	metadata *types.UpdateMetadata,
	update types.Update,
	mapping *types.UpdateAssetMapping,
	platform types.Platform,
) ([]types.ManifestAsset, types.ManifestAsset, error) {
	if mapping != nil {
		return manifestAssetsFromMapping(mapping, platform)
	}
	return manifestAssetsFromFolder(ctx, metadata, update, platform)
}

// manifestAssetsFromMapping needs no storage at all: the publish stored every
// field the manifest carries, so only the URL is built here.
func manifestAssetsFromMapping(mapping *types.UpdateAssetMapping, platform types.Platform) ([]types.ManifestAsset, types.ManifestAsset, error) {
	toManifestAsset := func(shaped types.ShapedAsset) (types.ManifestAsset, error) {
		assetURL, err := BuildBlobAssetURL(GetAssetEndpoint(), shaped.Hash, shaped.FileExtension, platform)
		if err != nil {
			return types.ManifestAsset{}, err
		}
		return types.ManifestAsset{
			Hash:          shaped.Hash,
			Key:           shaped.Key,
			FileExtension: shaped.FileExtension,
			ContentType:   shaped.ContentType,
			Url:           assetURL,
		}, nil
	}
	launchAsset, err := toManifestAsset(mapping.LaunchAsset)
	if err != nil {
		return nil, types.ManifestAsset{}, err
	}
	assets := make([]types.ManifestAsset, len(mapping.Assets))
	for i, shaped := range mapping.Assets {
		asset, err := toManifestAsset(shaped)
		if err != nil {
			return nil, types.ManifestAsset{}, err
		}
		assets[i] = asset
	}
	return assets, launchAsset, nil
}

// manifestAssetsFromFolder reads and hashes every file of the update, which is
// the only way to shape an update published before the mapping existed.
func manifestAssetsFromFolder(
	ctx context.Context,
	metadata *types.UpdateMetadata,
	update types.Update,
	platform types.Platform,
) ([]types.ManifestAsset, types.ManifestAsset, error) {
	platformSpecificMetadata, err := metadata.MetadataJSON.FileMetadata.PlatformMetadata(platform)
	if err != nil || platformSpecificMetadata.Bundle == "" {
		return nil, types.ManifestAsset{}, fmt.Errorf("platform %s not supported by update %s/%s/%s/%s", platform, update.AppId, update.Branch, update.RuntimeVersion, update.UpdateId)
	}
	var (
		assets = make([]types.ManifestAsset, len(platformSpecificMetadata.Assets))
		errs   = make(chan error, len(platformSpecificMetadata.Assets))
		wg     sync.WaitGroup
	)
	for i, a := range platformSpecificMetadata.Assets {
		wg.Add(1)
		go func(index int, asset types.Asset) {
			defer wg.Done()
			shapedAsset, errShape := shapeManifestAsset(ctx, update, &asset, false, platform)
			if errShape != nil {
				errs <- errShape
				return
			}
			assets[index] = shapedAsset
		}(i, a)
	}
	wg.Wait()
	close(errs)
	if len(errs) > 0 {
		return nil, types.ManifestAsset{}, <-errs
	}
	launchAsset, errShape := shapeManifestAsset(ctx, update, &types.Asset{Path: platformSpecificMetadata.Bundle}, true, platform)
	if errShape != nil {
		return nil, types.ManifestAsset{}, errShape
	}
	return assets, launchAsset, nil
}

// ComposeUpdateManifest builds the manifest an update serves. Pure: caching is
// the caller's business (the services manifest-response cache). mapping is nil
// for an update published before the files moved to cas/: its assets are then
// shaped by reading them back out of the update folder, as they always were.
func ComposeUpdateManifest(
	ctx context.Context,
	metadata *types.UpdateMetadata,
	update types.Update,
	storedMetadata *types.UpdateStoredMetadata,
	mapping *types.UpdateAssetMapping,
	platform types.Platform,
) (types.UpdateManifest, error) {
	expoConfig, errConfig := GetExpoConfig(ctx, update)
	if errConfig != nil {
		return types.UpdateManifest{}, errConfig
	}
	assets, launchAsset, err := manifestAssets(ctx, metadata, update, mapping, platform)
	if err != nil {
		return types.UpdateManifest{}, err
	}

	manifest := types.UpdateManifest{
		Id:             storedMetadata.UpdateUUID,
		CreatedAt:      metadata.CreatedAt,
		RunTimeVersion: update.RuntimeVersion,
		Metadata:       computeManifestMetadata(update),
		Extra: types.ExtraManifestData{
			ExpoClient: expoConfig,
			Branch:     update.Branch,
		},
		Assets:      assets,
		LaunchAsset: launchAsset,
	}
	return manifest, nil
}

func CreateRollbackDirective(update types.Update, commitTime string) (types.RollbackDirective, error) {
	return types.RollbackDirective{
		Type: "rollBackToEmbedded",
		Parameters: types.RollbackDirectiveParameters{
			CommitTime: commitTime,
		},
	}, nil
}

func CreateNoUpdateAvailableDirective() types.NoUpdateAvailableDirective {
	return types.NoUpdateAvailableDirective{
		Type: "noUpdateAvailable",
	}
}

func RetrieveUpdateStoredMetadata(ctx context.Context, update types.Update) (*types.UpdateStoredMetadata, error) {
	resolvedBucket := bucket.GetBucket()
	file, err := resolvedBucket.UpdateStore.GetFile(ctx, update, "update-metadata.json")
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, nil
	}
	defer file.Reader.Close()
	var metadata types.UpdateStoredMetadata
	err = json.NewDecoder(file.Reader).Decode(&metadata)
	if err != nil {
		return nil, err
	}
	return &metadata, nil
}

// Originally, this function returned a raw millisecond timestamp without parameters.
// When deployment clients (like the Expo CLI) send concurrent, parallel requests for
// both iOS and Android simultaneously, they arrive at the server in the same millisecond.
//
//   - In No-DB (Stateless) Mode: Outbound HTTP network hops to external Expo verification
//     APIs introduce variable internet delays. This naturally staggered the execution
//     threads across distinct millisecond clock ticks, hiding duplicate-ID risks.
//
//   - In DB Mode: Because operations complete in microseconds, both the iOS and Android
//     execution threads regularly reach this generation line within the exact same 1ms window.
//
// To prevent concurrent platform requests from generating identical IDs and triggering
// unique-key/constraint conflicts in relational stores, we append a deterministic
// platform identifier digit (+1 for iOS, +2 for Android) to the end of the timestamp,
// mathematically decoupling their identities under any hardware concurrency schedule.
func GenerateUpdateTimestamp(platform types.Platform) int64 {
	milli := time.Now().UnixNano() / int64(time.Millisecond)
	var platformModifier int64 = 0
	switch platform {
	case types.PlatformIOS:
		platformModifier = 1
	case types.PlatformAndroid:
		platformModifier = 2
	default:
		platformModifier = 9
	}
	return milli*10 + platformModifier
}

func ConvertUpdateTimestampToString(updateId int64) string {
	return fmt.Sprintf("%d", updateId)
}
