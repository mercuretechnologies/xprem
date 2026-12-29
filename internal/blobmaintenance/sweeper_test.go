package blobmaintenance

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
	"xprem/config"
	"xprem/internal/bucket"
	"xprem/internal/repository"
	"xprem/internal/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (f *maintenanceFixture) sweeper(blobs BlobDeleter, mode string, grace time.Duration) *Sweeper {
	return NewSweeper(f.engine, blobs, mode, grace, time.Minute, 300*time.Millisecond)
}

func (f *maintenanceFixture) maintain(ctx context.Context, sweeper *Sweeper) error {
	return NewMaintainer(f.engine, sweeper).Run(ctx)
}

func (f *maintenanceFixture) stored(t *testing.T, content string) bool {
	t.Helper()
	exists, err := f.blobs.Exists(context.Background(), f.appId, blobHash(content))
	require.NoError(t, err)
	return exists
}

func (f *maintenanceFixture) tracked(t *testing.T, content string) bool {
	t.Helper()
	var tracked bool
	require.NoError(t, f.pool.QueryRow(context.Background(),
		"SELECT EXISTS (SELECT 1 FROM tracked_blobs WHERE app_id = $1 AND hash = $2)", f.appId, blobHash(content)).Scan(&tracked))
	return tracked
}

func TestSweepDeletesOnlyBlobsLeftWithoutAReferencePastTheGrace(t *testing.T) {
	f := newMaintenanceFixture(t)
	ctx := context.Background()
	f.publish(t, "kept", "kept-bundle", "shared")
	f.publish(t, "gone", "gone-bundle", "shared")
	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "gone"))

	for _, sweeper := range []*Sweeper{
		f.sweeper(f.blobs, config.BlobCleanupOff, 0),
		f.sweeper(f.blobs, config.BlobCleanupDryRun, 0),
		f.sweeper(f.blobs, config.BlobCleanupDelete, time.Hour),
	} {
		require.NoError(t, f.maintain(ctx, sweeper))
		require.True(t, f.stored(t, "gone-bundle"), "mode %s, grace %s", sweeper.mode, sweeper.grace)
	}

	// Marks the blobs still in use as well: the sweep must not trust the mark.
	_, err := f.pool.Exec(ctx, "UPDATE tracked_blobs SET orphaned_at = now() WHERE app_id = $1", f.appId)
	require.NoError(t, err)
	require.NoError(t, f.maintain(ctx, f.sweeper(f.blobs, config.BlobCleanupDelete, 0)))
	assert.False(t, f.stored(t, "gone-bundle"))
	assert.False(t, f.tracked(t, "gone-bundle"))
	assert.True(t, f.stored(t, "kept-bundle"))
	assert.True(t, f.stored(t, "shared"))
}

func TestSweepLeavesAnAppAloneUntilItsBackfillIsComplete(t *testing.T) {
	f := newMaintenanceFixture(t)
	ctx := context.Background()
	f.publish(t, "main", "bundle", "asset")
	// The app as an upgrade finds it, with marks left by a branch deleted since.
	for _, statement := range []string{
		"DELETE FROM update_blobs WHERE app_id = $1",
		"DELETE FROM blob_backfills WHERE app_id = $1",
		"UPDATE tracked_blobs SET orphaned_at = now() - interval '1 day' WHERE app_id = $1",
	} {
		_, err := f.pool.Exec(ctx, statement, f.appId)
		require.NoError(t, err)
	}
	sweeper := f.sweeper(f.blobs, config.BlobCleanupDelete, 0)

	require.NoError(t, sweeper.sweepApp(ctx, repository.ToPgUUID(f.appId)))
	require.True(t, f.stored(t, "bundle"))
	require.True(t, f.stored(t, "asset"))

	require.NoError(t, f.maintain(ctx, sweeper))
	assert.True(t, f.stored(t, "bundle"))
	assert.True(t, f.stored(t, "asset"))

	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "main"))
	// The mark an earlier branch delete left while "main" was not recorded yet.
	_, err := f.pool.Exec(ctx, "UPDATE tracked_blobs SET orphaned_at = now() - interval '1 day' WHERE app_id = $1", f.appId)
	require.NoError(t, err)
	require.NoError(t, f.maintain(ctx, f.sweeper(f.blobs, config.BlobCleanupDelete, time.Hour)))
	require.True(t, f.stored(t, "bundle"), "swept before the delay had run from the end of the backfill")

	require.NoError(t, f.maintain(ctx, sweeper))
	assert.False(t, f.stored(t, "bundle"))
	assert.False(t, f.stored(t, "asset"))
}

type refusingDeleter struct {
	blobs     *bucket.BlobStore
	refused   string
	refusedAt chan time.Time
}

func (d *refusingDeleter) DeleteMany(ctx context.Context, appId string, hashes []string) (map[string]error, error) {
	deletable := slices.DeleteFunc(slices.Clone(hashes), func(hash string) bool { return hash == d.refused })
	failures, err := d.blobs.DeleteMany(ctx, appId, deletable)
	if len(deletable) < len(hashes) {
		failures[d.refused] = context.DeadlineExceeded
		d.refusedAt <- time.Now()
	}
	return failures, err
}

func TestSweepHoldsABlobTheStoreDidNotConfirmDeleted(t *testing.T) {
	f := newMaintenanceFixture(t)
	ctx := context.Background()
	f.publish(t, "gone", "unconfirmed", "deleted")
	reuse := f.publish(t, "other", "other-bundle")
	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "gone"))
	deleter := &refusingDeleter{blobs: f.blobs, refused: blobHash("unconfirmed"), refusedAt: make(chan time.Time, 1)}
	sweeper := f.sweeper(deleter, config.BlobCleanupDelete, 0)
	swept := make(chan error, 1)
	go func() { swept <- f.maintain(ctx, sweeper) }()

	var refusedAt time.Time
	select {
	case refusedAt = <-deleter.refusedAt:
	case err := <-swept:
		t.Fatalf("the sweep ended without deleting the blob: %v", err)
	}
	mapping := &types.UpdateAssetMapping{LaunchAsset: types.ShapedAsset{Hash: blobHash("unconfirmed")}}
	require.NoError(t, f.updates.StoreUpdateAssetMapping(ctx, reuse, mapping))

	assert.GreaterOrEqual(t, time.Since(refusedAt), sweeper.settleDelay, "a publish reached the blob before the store had settled")
	require.NoError(t, <-swept)
	assert.True(t, f.tracked(t, "unconfirmed"))
	assert.False(t, f.tracked(t, "deleted"))
}

type dyingDeleter struct{}

func (dyingDeleter) DeleteMany(context.Context, string, []string) (map[string]error, error) {
	return nil, errors.New("killed")
}

func TestAPublishWaitsForTheDeletesOfASweepThatDied(t *testing.T) {
	f := newMaintenanceFixture(t)
	ctx := context.Background()
	f.publish(t, "gone", "blob")
	reuse := f.publish(t, "other", "other-bundle")
	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "gone"))
	sweeper := NewSweeper(f.engine, dyingDeleter{}, config.BlobCleanupDelete, 0, 400*time.Millisecond, 400*time.Millisecond)
	start := time.Now()
	require.Error(t, f.maintain(ctx, sweeper))
	// A sweep that finds the blob gone must not lift the hold of the first.
	require.NoError(t, f.maintain(ctx, f.sweeper(f.blobs, config.BlobCleanupDelete, 0)))

	mapping := &types.UpdateAssetMapping{LaunchAsset: types.ShapedAsset{Hash: blobHash("blob")}}
	require.NoError(t, f.updates.StoreUpdateAssetMapping(ctx, reuse, mapping))
	assert.GreaterOrEqual(t, time.Since(start), 800*time.Millisecond, "a publish reached the blob while the store could still delete it")
}
