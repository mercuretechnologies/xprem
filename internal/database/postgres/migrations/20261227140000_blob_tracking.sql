-- +goose Up
-- +goose StatementBegin

-- A row per blob an update has named, whether or not it is stored yet.
CREATE TABLE tracked_blobs (
    app_id UUID NOT NULL REFERENCES apps (id) ON DELETE CASCADE,
    hash TEXT NOT NULL,
    orphaned_at TIMESTAMP WITH TIME ZONE,
    -- A delete of the blob may still reach the store until then, even once the
    -- server that sent it is dead.
    deleting_until TIMESTAMP WITH TIME ZONE,
    PRIMARY KEY (app_id, hash)
);

CREATE INDEX idx_tracked_blobs_orphaned ON tracked_blobs (app_id, orphaned_at) WHERE orphaned_at IS NOT NULL;

CREATE TABLE update_blobs (
    app_id UUID NOT NULL,
    hash TEXT NOT NULL,
    branch_id BIGINT NOT NULL,
    update_id BIGINT NOT NULL,
    PRIMARY KEY (app_id, hash, branch_id, update_id),
    FOREIGN KEY (branch_id, update_id) REFERENCES updates (branch_id, id) ON DELETE CASCADE
);

CREATE INDEX idx_update_blobs_update ON update_blobs (branch_id, update_id);

-- A row means every update the app had before tracking started is in update_blobs.
CREATE TABLE blob_backfills (
    app_id UUID PRIMARY KEY REFERENCES apps (id) ON DELETE CASCADE,
    completed_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE FUNCTION asset_mapping_blob_hashes(mapping JSONB) RETURNS SETOF TEXT AS $$
    SELECT DISTINCT hash
    FROM (
        SELECT mapping -> 'launchAsset' ->> 'hash' AS hash
        UNION ALL
        SELECT asset ->> 'hash'
        FROM jsonb_array_elements(
            CASE WHEN jsonb_typeof(mapping -> 'assets') = 'array' THEN mapping -> 'assets' ELSE '[]'::jsonb END
        ) AS asset
    ) AS named
    -- The hashes bucket.ValidateBlobHash accepts: one it refuses would stop the sweep.
    WHERE hash ~ '^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$'
$$ LANGUAGE sql IMMUTABLE;

CREATE FUNCTION track_update_blobs() RETURNS trigger AS $$
DECLARE
    update_app_id UUID;
    held_until TIMESTAMP WITH TIME ZONE;
BEGIN
    SELECT app_id INTO update_app_id FROM branches WHERE id = NEW.branch_id;

    -- Every writer locks these rows in hash order. The conflict locks a row even
    -- when the WHERE leaves it unchanged, so this waits for a sweep holding it.
    WITH taken AS (
        INSERT INTO tracked_blobs AS tracked (app_id, hash)
        SELECT update_app_id, hash
        FROM asset_mapping_blob_hashes(NEW.asset_mapping) AS hash
        ORDER BY hash
        ON CONFLICT (app_id, hash) DO UPDATE SET orphaned_at = NULL WHERE tracked.orphaned_at IS NOT NULL
        RETURNING tracked.deleting_until
    )
    SELECT max(deleting_until) INTO held_until FROM taken;

    -- Set only when the sweep that wrote it never finished. The caller looks for
    -- the blob next: by then it must be gone, or there to stay.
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

CREATE TRIGGER trg_track_update_blobs_insert
    AFTER INSERT ON updates
    FOR EACH ROW
    WHEN (NEW.asset_mapping IS NOT NULL)
    EXECUTE FUNCTION track_update_blobs();

CREATE TRIGGER trg_track_update_blobs_update
    AFTER UPDATE OF asset_mapping ON updates
    FOR EACH ROW
    WHEN (NEW.asset_mapping IS NOT NULL AND NEW.asset_mapping IS DISTINCT FROM OLD.asset_mapping)
    EXECUTE FUNCTION track_update_blobs();

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TRIGGER trg_track_update_blobs_update ON updates;
DROP TRIGGER trg_track_update_blobs_insert ON updates;
DROP FUNCTION track_update_blobs();
DROP FUNCTION asset_mapping_blob_hashes(JSONB);
DROP TABLE blob_backfills;
DROP TABLE update_blobs;
DROP TABLE tracked_blobs;

-- +goose StatementEnd
