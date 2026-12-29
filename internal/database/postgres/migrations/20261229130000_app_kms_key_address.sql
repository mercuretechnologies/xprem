-- +goose Up

ALTER TABLE apps ADD COLUMN IF NOT EXISTS kms_key_address TEXT;

-- +goose Down

ALTER TABLE apps DROP COLUMN IF EXISTS kms_key_address;
