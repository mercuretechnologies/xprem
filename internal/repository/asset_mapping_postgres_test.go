// Integration tests for updates.asset_mapping: the JSONB round trip and the
// NULL a pre-CAS row reads back as. Same TEST_DATABASE_URL gating as the
// rollout store tests.
package repository_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"xprem/internal/repository"
	"xprem/internal/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateAssetMappingRoundTripPostgres(t *testing.T) {
	fixture := newRolloutFixture(t)
	ctx := context.Background()

	created, err := fixture.updates.CreateUpdate(ctx, fixture.appId, 100, rolloutTestDefaultBranch, rolloutTestRuntime, "ios", "abc123", "", nil)
	require.NoError(t, err)

	// A row nobody stored a mapping on reads back nil, which is what tells the
	// publish path to fall back instead of blocking.
	stored, err := fixture.updates.GetUpdateAssetMapping(ctx, *created)
	require.NoError(t, err)
	assert.Nil(t, stored)

	mapping := &types.UpdateAssetMapping{
		LaunchAsset: types.ShapedAsset{Hash: "launch-hash", Key: "launch-key", FileExtension: ".bundle", ContentType: "application/javascript"},
		Assets:      []types.ShapedAsset{{Hash: "asset-hash", Key: "asset-key", FileExtension: ".png", ContentType: "image/png"}},
	}
	require.NoError(t, fixture.updates.StoreUpdateAssetMapping(ctx, *created, mapping))

	stored, err = fixture.updates.GetUpdateAssetMapping(ctx, *created)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, *mapping, *stored)
}

func TestGetUpdateAssetMappingUnknownUpdatePostgres(t *testing.T) {
	fixture := newRolloutFixture(t)

	stored, err := fixture.updates.GetUpdateAssetMapping(context.Background(), types.Update{
		AppId:    fixture.appId,
		Branch:   rolloutTestDefaultBranch,
		UpdateId: "999999",
	})
	require.NoError(t, err)
	assert.Nil(t, stored)
}

func TestCopyUpdateAssetMappingReportsADeletedSource(t *testing.T) {
	fixture := newRolloutFixture(t)
	ctx := context.Background()
	source, err := fixture.updates.CreateUpdate(ctx, fixture.appId, 100, rolloutTestDefaultBranch, rolloutTestRuntime, "ios", "abc123", "", nil)
	require.NoError(t, err)
	target, err := fixture.updates.CreateUpdate(ctx, fixture.appId, 200, rolloutTestDefaultBranch, rolloutTestRuntime, "ios", "abc123", "", nil)
	require.NoError(t, err)
	mapping := &types.UpdateAssetMapping{LaunchAsset: types.ShapedAsset{Hash: "launch-hash", Key: "launch-key"}}
	require.NoError(t, fixture.updates.StoreUpdateAssetMapping(ctx, *source, mapping))

	copied, err := fixture.updates.CopyUpdateAssetMapping(ctx, *source, *target)
	require.NoError(t, err)
	assert.True(t, copied)
	stored, err := fixture.updates.GetUpdateAssetMapping(ctx, *target)
	require.NoError(t, err)
	assert.Equal(t, mapping.LaunchAsset, stored.LaunchAsset)

	copied, err = fixture.updates.CopyUpdateAssetMapping(ctx, types.Update{AppId: fixture.appId, Branch: rolloutTestDefaultBranch, UpdateId: "300"}, *target)
	require.NoError(t, err)
	assert.False(t, copied)
}

func TestImportUpdateKeepsNoRowWhenItsBlobsAreMissing(t *testing.T) {
	fixture := newRolloutFixture(t)
	ctx := context.Background()
	blobMissing := errors.New("blob missing")

	_, err := fixture.updates.ImportUpdate(ctx, repository.ImportUpdateParams{
		AppId: fixture.appId, UpdateId: 100, BranchName: rolloutTestDefaultBranch, RuntimeVersion: rolloutTestRuntime,
		Platform: types.PlatformIOS, CreatedAt: time.Now(), CheckedAt: time.Now(),
		VerifyBlobs: func(context.Context) error { return blobMissing },
	})

	require.ErrorIs(t, err, blobMissing)
	exists, err := fixture.updates.UpdateExists(ctx, fixture.appId, rolloutTestDefaultBranch, 100)
	require.NoError(t, err)
	assert.False(t, exists)
}
