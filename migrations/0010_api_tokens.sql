-- Agent-friendly JSON API (/api/v1). api_tokens holds Bearer tokens: only the
-- sha256 of the token is stored (the plaintext is shown once at creation),
-- token_prefix keeps the first characters for the admin list. scope is one of
-- three hierarchical tiers: read < write < full.
--
-- api_idempotency_keys replays the stored response when a client retries a
-- write with the same Idempotency-Key; request_hash rejects reusing a key for
-- a different request. Rows older than 24h are pruned lazily on insert.

-- +goose Up
CREATE TABLE api_tokens (
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  token_prefix TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  scope TEXT NOT NULL DEFAULT 'read' CHECK (scope IN ('read', 'write', 'full')),
  last_used_at INTEGER, last_used_ip TEXT,
  expires_at INTEGER, revoked_at INTEGER,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);

CREATE TABLE api_idempotency_keys (
  token_id INTEGER NOT NULL REFERENCES api_tokens(id) ON DELETE CASCADE,
  key TEXT NOT NULL,
  request_hash TEXT NOT NULL,
  status INTEGER NOT NULL,
  response TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (token_id, key)
);
CREATE INDEX idx_api_idempotency_created ON api_idempotency_keys(created_at);

-- +goose Down
DROP TABLE IF EXISTS api_idempotency_keys;
DROP TABLE IF EXISTS api_tokens;
