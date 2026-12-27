-- +goose NO TRANSACTION
-- +goose Up

-- Deleting an update makes Postgres look up the rows that reference it through
-- fk_bundle_patches_source and fk_updates_control. Neither had an index on its
-- referencing columns: the primary keys of bundle_patches and updates only
-- narrow the lookup to the branch, so every deleted update read all the patch
-- rows and all the updates of its branch. Deleting a branch cascades to each of
-- its updates and paid that once per update.
--
-- A build that fails or is interrupted leaves an INVALID index behind and does
-- not record this migration, so the next start runs it again: the DROP removes
-- the leftover before the index is built anew.
DROP INDEX CONCURRENTLY IF EXISTS idx_bundle_patches_source;
CREATE INDEX CONCURRENTLY idx_bundle_patches_source
    ON bundle_patches (branch_id, source_update_id);

-- Only the control of a rollout carries a value, so the index stays tiny.
DROP INDEX CONCURRENTLY IF EXISTS idx_updates_control;
CREATE INDEX CONCURRENTLY idx_updates_control
    ON updates (branch_id, control_update_id)
    WHERE control_update_id IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS idx_updates_control;
DROP INDEX CONCURRENTLY IF EXISTS idx_bundle_patches_source;
