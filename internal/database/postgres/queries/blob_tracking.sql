-- name: CopyUpdateAssetMapping :execrows
-- The key share locks keep the source, and so its blob references, alive until
-- the target's own references are committed. Both rows are locked in the order a
-- branch delete locks them.
WITH locked AS (
    SELECT u.id, u.asset_mapping
    FROM updates u
    JOIN branches b ON b.id = u.branch_id
    WHERE b.app_id = @app_id AND b.name = @branch_name AND u.id IN (@source_id, @target_id)
    ORDER BY u.id
    FOR KEY SHARE OF u
), source AS (
    SELECT locked.asset_mapping FROM locked WHERE locked.id = @source_id
)
UPDATE updates target
SET asset_mapping = source.asset_mapping
FROM source
WHERE target.id = @target_id
  AND target.branch_id = (SELECT tb.id FROM branches tb WHERE tb.app_id = @app_id AND tb.name = @branch_name);

-- name: LockBranchForDelete :one
SELECT id FROM branches
WHERE name = $1 AND app_id = $2 AND NOT protected
FOR UPDATE;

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

-- name: DeleteBranchByID :exec
DELETE FROM branches WHERE id = $1;

-- name: ListAppsWithoutBlobBackfill :many
SELECT a.id FROM apps a
WHERE NOT EXISTS (SELECT 1 FROM blob_backfills done WHERE done.app_id = a.id)
ORDER BY a.id;

-- name: BackfillUpdateBlobs :one
-- One page of the app's updates, in key order; no row once past the last one.
-- The key share lock makes a delete of the branch wait: it would otherwise
-- remove the references between the two inserts below.
WITH page AS (
    SELECT u.branch_id, u.id, u.asset_mapping
    FROM updates u
    JOIN branches b ON b.id = u.branch_id
    WHERE b.app_id = @app_id
      AND (u.branch_id, u.id) > (@after_branch_id::bigint, @after_update_id::bigint)
    ORDER BY u.branch_id, u.id
    LIMIT @page_size
    FOR KEY SHARE OF u
), refs AS (
    SELECT page.branch_id, page.id, hash
    FROM page, asset_mapping_blob_hashes(page.asset_mapping) AS hash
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

-- name: ClaimOrphanedBlobs :many
-- Returns nothing for an app whose backfill is not complete: its references
-- are not all known yet. The grace also runs from its completion: a mark set
-- before that can be older than the deletion of the last branch using the blob.
-- Committed before the first delete is sent, so that a publish still waits for
-- the deletes of a server that died. Until then no other sweep takes the blob:
-- removing its row would lift that hold.
WITH due AS (
    SELECT tracked.hash
    FROM tracked_blobs tracked
    WHERE tracked.app_id = @app_id
      AND EXISTS (
          SELECT 1 FROM blob_backfills done
          WHERE done.app_id = tracked.app_id AND done.completed_at < now() - sqlc.arg('grace')::interval
      )
      AND tracked.orphaned_at < now() - sqlc.arg('grace')::interval
      AND (tracked.deleting_until IS NULL OR tracked.deleting_until < now())
      AND NOT EXISTS (
          SELECT 1 FROM update_blobs refs
          WHERE refs.app_id = tracked.app_id AND refs.hash = tracked.hash
      )
    ORDER BY tracked.orphaned_at
    LIMIT @batch_size
    FOR UPDATE OF tracked SKIP LOCKED
)
UPDATE tracked_blobs claimed
SET deleting_until = clock_timestamp() + sqlc.arg('hold')::interval
FROM due
WHERE claimed.app_id = @app_id AND claimed.hash = due.hash
RETURNING claimed.hash;

-- name: LockClaimedBlobs :many
-- Checks again what may have changed since the claim was committed.
SELECT tracked.hash
FROM tracked_blobs tracked
WHERE tracked.app_id = @app_id
  AND tracked.hash = ANY(@hashes::text[])
  AND tracked.orphaned_at < now() - sqlc.arg('grace')::interval
  AND NOT EXISTS (
      SELECT 1 FROM update_blobs refs
      WHERE refs.app_id = tracked.app_id AND refs.hash = tracked.hash
  )
FOR UPDATE OF tracked SKIP LOCKED;

-- name: CountOrphanedBlobs :one
-- What ClaimOrphanedBlobs would take, without the locks.
SELECT count(*)
FROM tracked_blobs tracked
WHERE tracked.app_id = @app_id
  AND EXISTS (
      SELECT 1 FROM blob_backfills done
      WHERE done.app_id = tracked.app_id AND done.completed_at < now() - sqlc.arg('grace')::interval
  )
  AND tracked.orphaned_at < now() - sqlc.arg('grace')::interval
  AND (tracked.deleting_until IS NULL OR tracked.deleting_until < now())
  AND NOT EXISTS (
      SELECT 1 FROM update_blobs refs
      WHERE refs.app_id = tracked.app_id AND refs.hash = tracked.hash
  );

-- name: DisableIdleInTransactionTimeout :exec
SELECT set_config('idle_in_transaction_session_timeout', '0', true);

-- name: DeleteTrackedBlobs :exec
DELETE FROM tracked_blobs
WHERE app_id = @app_id AND hash = ANY(@hashes::text[]);

-- name: RequeueOrphanedBlobs :exec
UPDATE tracked_blobs
SET orphaned_at = now(), deleting_until = NULL
WHERE app_id = @app_id AND hash = ANY(@hashes::text[]);

-- name: ListAppsWithOrphanedBlobs :many
SELECT DISTINCT app_id FROM tracked_blobs
WHERE orphaned_at IS NOT NULL
ORDER BY app_id;
