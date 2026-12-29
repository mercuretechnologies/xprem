-- name: LockBranchUpdates :exec
SELECT id FROM updates
WHERE branch_id = $1
ORDER BY id
FOR UPDATE;

-- name: LockBranchBlobs :exec
-- Hash order is the lock order of every writer of tracked_blobs.
SELECT tracked.hash
FROM tracked_blobs tracked
WHERE tracked.app_id = @app_id
  AND tracked.hash IN (SELECT refs.hash FROM update_blobs refs WHERE refs.branch_id = @branch_id)
ORDER BY tracked.hash
FOR UPDATE;

-- name: OrphanBranchBlobs :exec
-- Runs after LockBranchBlobs, in a statement of its own: only a snapshot taken
-- once the rows are locked sees what another branch deleted at the same time
-- has released.
UPDATE tracked_blobs tracked
SET orphaned_at = clock_timestamp()
WHERE tracked.app_id = @app_id
  AND tracked.hash IN (SELECT refs.hash FROM update_blobs refs WHERE refs.branch_id = @branch_id)
  AND NOT EXISTS (
      SELECT 1 FROM update_blobs other
      WHERE other.app_id = tracked.app_id AND other.hash = tracked.hash AND other.branch_id <> @branch_id
  );

-- name: ListAppsWithoutBlobBackfill :many
SELECT a.id FROM apps a
WHERE NOT EXISTS (SELECT 1 FROM blob_backfills done WHERE done.app_id = a.id)
ORDER BY a.id;

-- name: BackfillUpdateBlobs :one
-- The key share locks make a delete of the app or of a branch wait: it would
-- otherwise remove the references between the two inserts below. They are taken
-- in the order of those deletes, the app then its branches.
WITH page AS (
    SELECT u.branch_id, u.id, u.asset_mapping
    FROM updates u
    JOIN branches b ON b.id = u.branch_id
    WHERE b.app_id = @app_id
      AND (u.branch_id, u.id) > (@after_branch_id::bigint, @after_update_id::bigint)
    ORDER BY u.branch_id, u.id
    LIMIT @page_size
), locked_app AS (
    SELECT id FROM apps WHERE id = @app_id FOR KEY SHARE
), locked_branches AS (
    SELECT b.id
    FROM branches b
    JOIN locked_app ON locked_app.id = b.app_id
    WHERE b.id IN (SELECT page.branch_id FROM page)
    FOR KEY SHARE OF b
), refs AS (
    SELECT page.branch_id, page.id, hash
    FROM page
    JOIN locked_branches ON locked_branches.id = page.branch_id,
    asset_mapping_blob_hashes(page.asset_mapping) AS hash
    WHERE page.asset_mapping IS NOT NULL
), tracked AS (
    INSERT INTO tracked_blobs AS tracked (app_id, hash)
    SELECT @app_id, named.hash FROM (SELECT DISTINCT refs.hash FROM refs) AS named
    ORDER BY named.hash
    ON CONFLICT (app_id, hash) DO UPDATE SET orphaned_at = NULL WHERE tracked.orphaned_at IS NOT NULL
), referenced AS (
    INSERT INTO update_blobs (app_id, hash, branch_id, update_id)
    SELECT @app_id, refs.hash, refs.branch_id, refs.id FROM refs
    ON CONFLICT DO NOTHING
)
SELECT page.branch_id, page.id FROM page
ORDER BY page.branch_id DESC, page.id DESC
LIMIT 1;

-- name: MarkBlobBackfillComplete :exec
INSERT INTO blob_backfills (app_id) VALUES ($1)
ON CONFLICT (app_id) DO NOTHING;
