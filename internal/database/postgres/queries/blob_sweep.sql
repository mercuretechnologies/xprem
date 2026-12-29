-- name: ListAppsWithOrphanedBlobs :many
SELECT DISTINCT app_id FROM tracked_blobs
WHERE orphaned_at IS NOT NULL
ORDER BY app_id;

-- name: ClaimOrphanedBlobs :many
-- The grace also runs from the end of the backfill: a mark set before that can
-- be older than the deletion of the last branch using the blob.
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
