-- +goose Up

ALTER TABLE apps ADD COLUMN IF NOT EXISTS gcp_secret_version_name_public TEXT;
ALTER TABLE apps ADD COLUMN IF NOT EXISTS gcp_secret_version_name_private TEXT;

-- +goose Down

ALTER TABLE apps DROP COLUMN IF EXISTS gcp_secret_version_name_public;
ALTER TABLE apps DROP COLUMN IF EXISTS gcp_secret_version_name_private;
