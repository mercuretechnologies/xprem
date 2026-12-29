package blobmaintenance

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"os"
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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

type maintenanceFixture struct {
	pool     *pgxpool.Pool
	engine   *database.Engine
	branches *repository.PostgresBranchRepository
	updates  *repository.PostgresUpdateRepository
	blobs    *bucket.BlobStore
	appId    string
	nextId   int64
}

func newMaintenanceFixture(t *testing.T) *maintenanceFixture {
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
	fixture := &maintenanceFixture{
		pool:     pool,
		engine:   engine,
		branches: repository.NewPostgresBranchRepository(engine),
		updates:  repository.NewPostgresUpdateRepository(engine),
		blobs:    bucket.Open(objectstore.ModeLocal, t.TempDir(), "").BlobStore,
		appId:    uuid.NewString(),
		nextId:   time.Now().UnixMilli() * 10,
	}
	_, err = pool.Exec(context.Background(), "INSERT INTO apps (id, name) VALUES ($1, $2)", fixture.appId, "blob-maintenance-test")
	require.NoError(t, err)
	// A run covers every app of the database: leave it none of this test's.
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DELETE FROM apps WHERE id = $1", fixture.appId)
		require.NoError(t, err)
	})
	_, err = fixture.branches.CreateRuntimeVersion(context.Background(), fixture.appId, "1")
	require.NoError(t, err)
	return fixture
}

func blobHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (f *maintenanceFixture) publish(t *testing.T, branch string, contents ...string) types.Update {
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

func (f *maintenanceFixture) markedUnused(t *testing.T) []string {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), "SELECT hash FROM tracked_blobs WHERE app_id = $1 AND orphaned_at IS NOT NULL", f.appId)
	require.NoError(t, err)
	hashes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return hashes
}

func (f *maintenanceFixture) forgetRecordedUpdates(t *testing.T) {
	t.Helper()
	for _, table := range []string{"update_blobs", "tracked_blobs", "blob_backfills"} {
		_, err := f.pool.Exec(context.Background(), "DELETE FROM "+table+" WHERE app_id = $1", f.appId)
		require.NoError(t, err)
	}
}

func TestDeletingABranchMarksOnlyTheBlobsNoOtherBranchUses(t *testing.T) {
	f := newMaintenanceFixture(t)
	ctx := context.Background()
	f.publish(t, "kept", "kept-bundle", "shared")
	f.publish(t, "deleted", "deleted-bundle", "deleted-asset", "shared")

	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "deleted"))
	assert.ElementsMatch(t, []string{blobHash("deleted-bundle"), blobHash("deleted-asset")}, f.markedUnused(t))

	f.publish(t, "kept", "new-bundle", "deleted-asset")
	assert.Equal(t, []string{blobHash("deleted-bundle")}, f.markedUnused(t))
}

func TestABlobSharedByTwoBranchesDeletedAtOnceIsMarked(t *testing.T) {
	f := newMaintenanceFixture(t)
	ctx := context.Background()
	for range 20 {
		f.publish(t, "a", "shared")
		f.publish(t, "b", "shared")
		var deletes errgroup.Group
		for _, branch := range []string{"a", "b"} {
			deletes.Go(func() error { return f.branches.DeleteBranchByName(ctx, f.appId, branch) })
		}
		require.NoError(t, deletes.Wait())
		require.Equal(t, []string{blobHash("shared")}, f.markedUnused(t))
	}
}

func TestPublishAndBranchDeleteOfTheSameBlobsDoNotDeadlock(t *testing.T) {
	f := newMaintenanceFixture(t)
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

func TestUpdatesOlderThanTheTrackingAreRecorded(t *testing.T) {
	f := newMaintenanceFixture(t)
	ctx := context.Background()
	f.publish(t, "kept", "shared")
	published := f.publish(t, "deleted", "bundle", "shared")
	_, err := f.pool.Exec(ctx, `
		INSERT INTO updates (id, branch_id, runtime_version_id, update_type, platform, commit_hash, asset_mapping)
		SELECT u.id + page, u.branch_id, u.runtime_version_id, u.update_type, u.platform, u.commit_hash,
		       jsonb_set(u.asset_mapping, '{launchAsset,hash}', to_jsonb(left(md5(page::text) || md5(page::text), 42) || 'A'))
		FROM updates u, generate_series(1, $2) AS page
		WHERE u.id = $1::bigint`, published.UpdateId, backfillPageSize)
	require.NoError(t, err)
	f.forgetRecordedUpdates(t)

	require.NoError(t, NewMaintainer(f.engine, f.sweeper(f.blobs, config.BlobCleanupOff, 0)).Run(ctx))

	require.NoError(t, f.branches.DeleteBranchByName(ctx, f.appId, "deleted"))
	marked := f.markedUnused(t)
	assert.Len(t, marked, backfillPageSize+1)
	assert.NotContains(t, marked, blobHash("shared"))
}

func TestAnAppCanBeDeletedWhileItsOlderUpdatesAreRecorded(t *testing.T) {
	ctx := context.Background()
	mapping := &types.UpdateAssetMapping{}
	for i := range 300 {
		mapping.Assets = append(mapping.Assets, types.ShapedAsset{Hash: blobHash(strconv.Itoa(i))})
	}
	for range 5 {
		f := newMaintenanceFixture(t)
		for range 10 {
			require.NoError(t, f.updates.StoreUpdateAssetMapping(ctx, f.publish(t, "main", "bundle"), mapping))
		}
		f.forgetRecordedUpdates(t)
		var both errgroup.Group
		both.Go(func() error {
			_, err := f.engine.Queries.BackfillUpdateBlobs(ctx, pgdb.BackfillUpdateBlobsParams{AppID: repository.ToPgUUID(f.appId), PageSize: backfillPageSize})
			if database.IsNoRows(err) {
				return nil
			}
			return err
		})
		both.Go(func() error {
			time.Sleep(5 * time.Millisecond)
			_, err := f.pool.Exec(ctx, "DELETE FROM apps WHERE id = $1", f.appId)
			return err
		})
		require.NoError(t, both.Wait())
	}
}
