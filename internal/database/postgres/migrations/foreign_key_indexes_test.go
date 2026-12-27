package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"xprem/internal/database/postgres"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

const foreignKeyIndexesVersion = 20261227120000

func TestForeignKeyIndexesMigration(t *testing.T) {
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
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	db, err := sql.Open("pgx", dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	// (exists, valid, unique) of an index, by name.
	indexState := func(name string) (bool, bool, bool) {
		var valid, unique bool
		err := pool.QueryRow(ctx, `SELECT i.indisvalid, i.indisunique FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			WHERE c.relname = $1 AND c.relnamespace = current_schema()::regnamespace`, name).Scan(&valid, &unique)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, false
		}
		require.NoError(t, err)
		return true, valid, unique
	}
	requireBuilt := func() {
		t.Helper()
		for _, name := range []string{"idx_bundle_patches_source", "idx_updates_control"} {
			exists, valid, unique := indexState(name)
			require.True(t, exists, name)
			require.True(t, valid, name)
			require.False(t, unique, name)
		}
	}
	requireBuilt()

	t.Run("down removes both indexes and up builds them again", func(t *testing.T) {
		require.NoError(t, goose.DownTo(db, "migrations", foreignKeyIndexesVersion-1))
		for _, name := range []string{"idx_bundle_patches_source", "idx_updates_control"} {
			exists, _, _ := indexState(name)
			require.False(t, exists, name)
		}
		require.NoError(t, goose.Up(db, "migrations", goose.WithAllowMissing()))
		requireBuilt()
	})

	t.Run("an invalid index left by a failed build is replaced", func(t *testing.T) {
		appID := uuid.NewString()
		_, err := pool.Exec(ctx, "INSERT INTO apps (id, name) VALUES ($1, $2)", appID, "fk-indexes-"+appID[:8])
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM apps WHERE id = $1", appID) })
		var branchID, runtimeVersionID int64
		require.NoError(t, pool.QueryRow(ctx, "INSERT INTO branches (app_id, name) VALUES ($1, 'production') RETURNING id", appID).Scan(&branchID))
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM branches WHERE id = $1", branchID) })
		require.NoError(t, pool.QueryRow(ctx, "INSERT INTO runtime_versions (app_id, version) VALUES ($1, '1') RETURNING id", appID).Scan(&runtimeVersionID))
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), "DELETE FROM runtime_versions WHERE id = $1", runtimeVersionID)
		})
		for _, id := range []int64{1, 2, 3} {
			_, err = pool.Exec(ctx, "INSERT INTO updates (id, branch_id, runtime_version_id, update_type, commit_hash, platform, checked_at) VALUES ($1, $2, $3, 0, 'abc', 'ios', now())", id, branchID, runtimeVersionID)
			require.NoError(t, err)
		}
		// Two patches share the source update 1.
		for _, target := range []int64{2, 3} {
			_, err = pool.Exec(ctx, "INSERT INTO bundle_patches (branch_id, target_update_id, source_update_id, status) VALUES ($1, $2, 1, 'stored')", branchID, target)
			require.NoError(t, err)
		}

		// The state a start interrupted during the build leaves: the index is
		// there but INVALID, and the migration is not recorded. A unique build
		// over the duplicate source fails the same way an interrupted one does.
		_, err = pool.Exec(ctx, "DROP INDEX CONCURRENTLY idx_bundle_patches_source")
		require.NoError(t, err)
		_, err = pool.Exec(ctx, "CREATE UNIQUE INDEX CONCURRENTLY idx_bundle_patches_source ON bundle_patches (branch_id, source_update_id)")
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "23505", pgErr.Code)
		exists, valid, _ := indexState("idx_bundle_patches_source")
		require.True(t, exists)
		require.False(t, valid)
		_, err = pool.Exec(ctx, "DELETE FROM goose_db_version WHERE version_id = $1", int64(foreignKeyIndexesVersion))
		require.NoError(t, err)

		require.NoError(t, goose.Up(db, "migrations", goose.WithAllowMissing()))
		requireBuilt()
	})
}
