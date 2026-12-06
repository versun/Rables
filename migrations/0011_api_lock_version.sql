-- Agent-friendly JSON API hardening. lock_version is the Rails-style
-- optimistic-locking counter behind the API's ETag/If-Match: every article/tag
-- UPDATE atomically increments it, so each version number is unique per write
-- (unlike second-resolution updated_at, which two fast writes share). API
-- writes that accept If-Match fold the version check into the same UPDATE
-- statement (WHERE lock_version = ?), which makes the check atomic with the
-- write - a pre-check followed by an unconditional write let two clients both
-- pass and overwrite each other.
--
-- api_idempotency_keys.response_headers stores the response headers of the
-- original write (ETag in particular) as a JSON object so an idempotent replay
-- restores them; without it a replayed create lost its ETag and the client
-- could not chain an If-Match update from the replayed response.

-- +goose Up
ALTER TABLE articles ADD COLUMN lock_version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tags ADD COLUMN lock_version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE api_idempotency_keys ADD COLUMN response_headers TEXT NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE articles DROP COLUMN lock_version;
ALTER TABLE tags DROP COLUMN lock_version;
ALTER TABLE api_idempotency_keys DROP COLUMN response_headers;
