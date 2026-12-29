-- +goose Up
-- +goose StatementBegin

-- A delete of the blob may still reach the store until then, even once the
-- server that sent it is dead.
ALTER TABLE tracked_blobs ADD COLUMN deleting_until TIMESTAMP WITH TIME ZONE;

CREATE INDEX idx_tracked_blobs_orphaned ON tracked_blobs (app_id, orphaned_at) WHERE orphaned_at IS NOT NULL;

CREATE OR REPLACE FUNCTION track_update_blobs() RETURNS trigger AS $$
DECLARE
    update_app_id UUID;
    held_until TIMESTAMP WITH TIME ZONE;
BEGIN
    SELECT app_id INTO update_app_id FROM branches WHERE id = NEW.branch_id;

    -- Every writer locks these rows in hash order. The conflict locks a row even
    -- when the WHERE leaves it unchanged, so this waits for a branch delete
    -- or a sweep holding it.
    WITH taken AS (
        INSERT INTO tracked_blobs AS tracked (app_id, hash)
        SELECT update_app_id, hash
        FROM asset_mapping_blob_hashes(NEW.asset_mapping) AS hash
        ORDER BY hash
        ON CONFLICT (app_id, hash) DO UPDATE SET orphaned_at = NULL WHERE tracked.orphaned_at IS NOT NULL
        RETURNING tracked.deleting_until
    )
    SELECT max(deleting_until) INTO held_until FROM taken;

    -- The sweep that wrote it died, or has not locked the rows yet. The caller
    -- looks for the blob next: by then it must be gone, or there to stay.
    IF held_until IS NOT NULL THEN
        PERFORM pg_sleep(extract(epoch FROM held_until - clock_timestamp()));
        UPDATE tracked_blobs SET deleting_until = NULL
        WHERE app_id = update_app_id
          AND deleting_until IS NOT NULL
          AND hash IN (SELECT asset_mapping_blob_hashes(NEW.asset_mapping));
    END IF;

    INSERT INTO update_blobs (app_id, hash, branch_id, update_id)
    SELECT update_app_id, hash, NEW.branch_id, NEW.id
    FROM asset_mapping_blob_hashes(NEW.asset_mapping) AS hash
    ON CONFLICT DO NOTHING;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- The restored trigger no longer waits for the deletes still on their way.
LOCK TABLE tracked_blobs IN ACCESS EXCLUSIVE MODE;
SELECT pg_sleep(greatest(0, extract(epoch FROM max(deleting_until) - clock_timestamp()))) FROM tracked_blobs;

CREATE OR REPLACE FUNCTION track_update_blobs() RETURNS trigger AS $$
DECLARE
    update_app_id UUID;
BEGIN
    SELECT app_id INTO update_app_id FROM branches WHERE id = NEW.branch_id;

    -- Every writer locks these rows in hash order. The conflict locks a row even
    -- when the WHERE leaves it unchanged, so this waits for a branch delete
    -- marking it.
    INSERT INTO tracked_blobs AS tracked (app_id, hash)
    SELECT update_app_id, hash
    FROM asset_mapping_blob_hashes(NEW.asset_mapping) AS hash
    ORDER BY hash
    ON CONFLICT (app_id, hash) DO UPDATE SET orphaned_at = NULL WHERE tracked.orphaned_at IS NOT NULL;

    INSERT INTO update_blobs (app_id, hash, branch_id, update_id)
    SELECT update_app_id, hash, NEW.branch_id, NEW.id
    FROM asset_mapping_blob_hashes(NEW.asset_mapping) AS hash
    ON CONFLICT DO NOTHING;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP INDEX idx_tracked_blobs_orphaned;
ALTER TABLE tracked_blobs DROP COLUMN deleting_until;

-- +goose StatementEnd
