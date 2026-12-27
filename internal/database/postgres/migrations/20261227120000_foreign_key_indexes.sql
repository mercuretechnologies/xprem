-- +goose NO TRANSACTION
-- +goose Up

-- The DROP removes the invalid index a failed build leaves behind.
DROP INDEX CONCURRENTLY IF EXISTS idx_bundle_patches_source;
CREATE INDEX CONCURRENTLY idx_bundle_patches_source
    ON bundle_patches (branch_id, source_update_id);

DROP INDEX CONCURRENTLY IF EXISTS idx_updates_control;
CREATE INDEX CONCURRENTLY idx_updates_control
    ON updates (branch_id, control_update_id)
    WHERE control_update_id IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS idx_updates_control;
DROP INDEX CONCURRENTLY IF EXISTS idx_bundle_patches_source;
