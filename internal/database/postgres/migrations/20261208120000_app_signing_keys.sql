-- +goose Up
-- The original 'main' key stays in its existing columns and retains its AAD.
ALTER TABLE apps ADD COLUMN additional_signing_keys JSONB NOT NULL DEFAULT '{}';

-- +goose Down
-- Once a certificate ships, dropping its private key would strand that build.
LOCK TABLE apps IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM apps WHERE additional_signing_keys <> '{}'::jsonb) THEN
        RAISE EXCEPTION 'Cannot remove signing-key storage while rotated keys are in use';
    END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE apps DROP COLUMN additional_signing_keys;
