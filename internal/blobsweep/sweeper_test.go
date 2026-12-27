package blobsweep

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"xprem/config"
	"xprem/internal/bucket"
	"xprem/internal/database"
	"xprem/internal/database/postgres"
	"xprem/internal/database/postgres/pgdb"
	"xprem/internal/objectstore"
	"xprem/internal/repository"
	"xprem/internal/types"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

type sweepFixture struct {
	pool     *pgxpool.Pool
	engine   *database.Engine
	branches *repository.PostgresBranchRepository
	updates  *repository.PostgresUpdateRepository
	blobs    *bucket.BlobStore
	appId    string
	nextId   int64
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL must be set in CI")
		}
		t.Skip("TEST_DATABASE_URL not set")
	}
	t.Setenv("ADMIN_EMAIL", "seed-admin@example.com")
	t.Setenv("ADMIN_PASSWORD", "Sup3rSecret!")
	postgres.RunDBMigrations(dbURL)
	pool, err := pgxpool.New(context.Background(), dbURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	engine := &database.Engine{Queries: pgdb.New(pool), DB: pool}
	fixture := &sweepFixture{
		pool:     pool,
		engine:   engine,
		branches: repository.NewPostgresBranchRepository(engine),
		updates:  repository.NewPostgresUpdateRepository(engine),
		blobs:    bucket.Open(objectstore.ModeLocal, t.TempDir(), "").BlobStore,
		appId:    uuid.NewString(),
		nextId:   time.Now().UnixMilli() * 10,
	}
	_, err = pool.Exec(context.Background(), "INSERT INTO apps (id, name) VALUES ($1, $2)", fixture.appId, "blob-sweep-test")
	require.NoError(t, err)
	// A sweep covers every app of the database: leave it none of this test's.
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DELETE FROM apps WHERE id = $1", fixture.appId)
		require.NoError(t, err)
	})
	_, err = fixture.branches.CreateRuntimeVersion(context.Background(), fixture.appId, "1")
	require.NoError(t, err)
	return fixture
}

func (f *sweepFixture) sweeper(blobs BlobDeleter, mode string, grace time.Duration) *Sweeper {
	return New(f.engine, blobs, mode, grace, time.Minute, 300*time.Millisecond)
}

func blobHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// publish stores the named blobs and an update of the branch that uses them.
func (f *sweepFixture) publish(t *testing.T, branch string, contents ...string) types.Update {
	t.Helper()
	ctx := context.Background()
	if _, err := f.branches.InsertBranch(ctx, f.appId, branch); err != nil {
		var exists *repository.ErrResourceAlreadyExists
		require.ErrorAs(t, err, &exists)
	}
	f.nextId++
	update, err := f.updates.CreateUpdate(ctx, f.appId, f.nextId, branch, "1", types.PlatformIOS, "commit", "", nil)
	require.NoError(t, err)
	mapping := &types.UpdateAssetMapping{LaunchAsset: types.ShapedAsset{Hash: blobHash(contents[0])}}
	for _, content := range contents {
		require.NoError(t, f.blobs.Put(ctx, f.appId, blobHash(content), strings.NewReader(content)))
	}
	for _, content := range contents[1:] {
		mapping.Assets = append(mapping.Assets, types.ShapedAsset{Hash: blobHash(content)})
	}
	require.NoError(t, f.updates.StoreUpdateAssetMapping(ctx, *update, mapping))
	return *update
}

func (f *sweepFixture) stored(t *testing.T, content string) bool {
	t.Helper()
	exists, err := f.blobs.Exists(context.Background(), f.appId, blobHash(content))
	require.NoError(t, err)
	return exists
}

func (f *sweepFixture) tracked(t *testing.T, content string) bool {
	t.Helper()
	var tracked bool
	require.NoError(t, f.pool.QueryRow(context.Background(),
		"SELECT EXISTS (SELECT 1 FROM tracked_blobs WHERE app_id = $1 AND hash = $2)", f.appId, blobHash(content)).Scan(&tracked))
	return tracked
}

func TestSweepDeletesOnlyBlobsLeftWithoutAReferencePastTheGrace(t *testing.T) {
	f := newSweepFixture(t)
	ctx := context.Background()
	f.publish(t, "kept", "kept-bundle", "shared")
	f.publish(t, "gone", "gone-bundle", "shared")
	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "gone"))

	for _, sweeper := range []*Sweeper{
		f.sweeper(f.blobs, config.BlobCleanupOff, 0),
		f.sweeper(f.blobs, config.BlobCleanupDryRun, 0),
		f.sweeper(f.blobs, config.BlobCleanupDelete, time.Hour),
	} {
		require.NoError(t, sweeper.Run(ctx))
		require.True(t, f.stored(t, "gone-bundle"), "mode %s, grace %s", sweeper.mode, sweeper.grace)
	}

	// Marks the blobs still in use as well: the sweep must not trust the mark.
	_, err := f.pool.Exec(ctx, "UPDATE tracked_blobs SET orphaned_at = now() WHERE app_id = $1", f.appId)
	require.NoError(t, err)
	require.NoError(t, f.sweeper(f.blobs, config.BlobCleanupDelete, 0).Run(ctx))
	assert.False(t, f.stored(t, "gone-bundle"))
	assert.False(t, f.tracked(t, "gone-bundle"))
	assert.True(t, f.stored(t, "kept-bundle"))
	assert.True(t, f.stored(t, "shared"))
}

func TestSweepFreesABlobSharedByTwoBranchesDeletedAtOnce(t *testing.T) {
	f := newSweepFixture(t)
	ctx := context.Background()
	for range 20 {
		f.publish(t, "a", "shared")
		f.publish(t, "b", "shared")
		var deletes errgroup.Group
		for _, branch := range []string{"a", "b"} {
			deletes.Go(func() error { return f.branches.DeleteBranchByName(ctx, f.appId, branch) })
		}
		require.NoError(t, deletes.Wait())
		require.NoError(t, f.sweeper(f.blobs, config.BlobCleanupDelete, 0).Run(ctx))
		require.False(t, f.stored(t, "shared"))
	}
}

func TestPublishAndBranchDeleteOfTheSameBlobsDoNotDeadlock(t *testing.T) {
	f := newSweepFixture(t)
	ctx := context.Background()
	mapping := &types.UpdateAssetMapping{}
	for i := range 300 {
		mapping.Assets = append(mapping.Assets, types.ShapedAsset{Hash: blobHash(strconv.Itoa(i))})
	}
	for range 10 {
		require.NoError(t, f.updates.StoreUpdateAssetMapping(ctx, f.publish(t, "deleted", "bundle"), mapping))
		published := f.publish(t, "published", "bundle")
		var both errgroup.Group
		both.Go(func() error { return f.branches.DeleteBranchByName(ctx, f.appId, "deleted") })
		both.Go(func() error { return f.updates.StoreUpdateAssetMapping(ctx, published, mapping) })
		require.NoError(t, both.Wait())
	}
}

func TestSweepLeavesAnAppAloneUntilItsBackfillIsComplete(t *testing.T) {
	f := newSweepFixture(t)
	ctx := context.Background()
	f.publish(t, "main", "bundle", "asset")
	// The app as an upgrade finds it: updates without recorded references, and
	// a blob that a branch deleted meanwhile has marked.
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

	require.NoError(t, sweeper.Run(ctx))
	assert.True(t, f.stored(t, "bundle"))
	assert.True(t, f.stored(t, "asset"))

	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "main"))
	// The mark an earlier branch delete left while "main" was not recorded yet.
	_, err := f.pool.Exec(ctx, "UPDATE tracked_blobs SET orphaned_at = now() - interval '1 day' WHERE app_id = $1", f.appId)
	require.NoError(t, err)
	require.NoError(t, f.sweeper(f.blobs, config.BlobCleanupDelete, time.Hour).Run(ctx))
	require.True(t, f.stored(t, "bundle"), "swept before the delay had run from the end of the backfill")

	require.NoError(t, sweeper.Run(ctx))
	assert.False(t, f.stored(t, "bundle"))
	assert.False(t, f.stored(t, "asset"))
}

type refusingDeleter struct {
	blobs   *bucket.BlobStore
	refused string
	called  chan struct{}
}

func (d *refusingDeleter) DeleteMany(ctx context.Context, appId string, hashes []string) (map[string]error, error) {
	deletable := slices.DeleteFunc(slices.Clone(hashes), func(hash string) bool { return hash == d.refused })
	failures, err := d.blobs.DeleteMany(ctx, appId, deletable)
	if len(deletable) < len(hashes) {
		failures[d.refused] = context.DeadlineExceeded
		close(d.called)
	}
	return failures, err
}

func TestSweepHoldsABlobTheStoreDidNotConfirmDeleted(t *testing.T) {
	f := newSweepFixture(t)
	ctx := context.Background()
	f.publish(t, "gone", "unconfirmed", "deleted")
	reuse := f.publish(t, "other", "other-bundle")
	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "gone"))
	deleter := &refusingDeleter{blobs: f.blobs, refused: blobHash("unconfirmed"), called: make(chan struct{})}
	sweeper := f.sweeper(deleter, config.BlobCleanupDelete, 0)
	swept := make(chan error, 1)
	go func() { swept <- sweeper.Run(ctx) }()

	select {
	case <-deleter.called:
	case err := <-swept:
		t.Fatalf("the sweep ended without deleting the blob: %v", err)
	}
	start := time.Now()
	mapping := &types.UpdateAssetMapping{LaunchAsset: types.ShapedAsset{Hash: blobHash("unconfirmed")}}
	require.NoError(t, f.updates.StoreUpdateAssetMapping(ctx, reuse, mapping))

	assert.GreaterOrEqual(t, time.Since(start), sweeper.settle*8/10, "a publish reached the blob before the store had settled")
	require.NoError(t, <-swept)
	assert.True(t, f.tracked(t, "unconfirmed"))
	assert.False(t, f.tracked(t, "deleted"))
}

type dyingDeleter struct{}

func (dyingDeleter) DeleteMany(context.Context, string, []string) (map[string]error, error) {
	return nil, errors.New("killed")
}

func TestAPublishWaitsForTheDeletesOfASweepThatDied(t *testing.T) {
	f := newSweepFixture(t)
	ctx := context.Background()
	f.publish(t, "gone", "blob")
	reuse := f.publish(t, "other", "other-bundle")
	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "gone"))
	sweeper := New(f.engine, dyingDeleter{}, config.BlobCleanupDelete, 0, 400*time.Millisecond, 400*time.Millisecond)
	start := time.Now()
	require.Error(t, sweeper.Run(ctx))
	// A sweep that finds the blob gone must not lift the hold of the first.
	require.NoError(t, f.sweeper(f.blobs, config.BlobCleanupDelete, 0).Run(ctx))

	mapping := &types.UpdateAssetMapping{LaunchAsset: types.ShapedAsset{Hash: blobHash("blob")}}
	require.NoError(t, f.updates.StoreUpdateAssetMapping(ctx, reuse, mapping))
	assert.GreaterOrEqual(t, time.Since(start), 800*time.Millisecond, "a publish reached the blob while the store could still delete it")

	// The hold ends with the publish: the next one does not wait.
	start = time.Now()
	f.publish(t, "next", "blob")
	assert.Less(t, time.Since(start), 400*time.Millisecond)
}
