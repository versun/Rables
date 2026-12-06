-- Agent-friendly JSON API (/api/v1): tokens, idempotency replay and the
-- few read helpers the API needs beyond the admin queries.

-- name: CreateAPIToken :one
INSERT INTO api_tokens (user_id, name, token_prefix, token_hash, scope, expires_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: ListAPITokens :many
SELECT * FROM api_tokens ORDER BY revoked_at IS NOT NULL, id DESC;

-- name: GetActiveAPITokenByHash :one
SELECT * FROM api_tokens WHERE token_hash = ? AND revoked_at IS NULL;

-- name: TouchAPIToken :exec
UPDATE api_tokens SET last_used_at = ?, last_used_ip = ? WHERE id = ?;

-- name: RevokeAPIToken :execrows
UPDATE api_tokens SET revoked_at = ?, updated_at = ? WHERE id = ? AND revoked_at IS NULL;

-- name: GetAPIIdempotencyKey :one
SELECT * FROM api_idempotency_keys WHERE token_id = ? AND key = ?;

-- Idempotency reservation: inserted BEFORE the write runs so the unique
-- primary key itself is the atomic claim - two concurrent retries of the
-- same key cannot both pass a check-then-insert and duplicate the write.
-- A pending row has status 0 and empty response; Complete fills them in.
-- name: ReserveAPIIdempotencyKey :exec
INSERT INTO api_idempotency_keys (token_id, key, request_hash, status, response, response_headers, created_at)
VALUES (?, ?, ?, 0, '', '{}', ?);

-- The created_at guard is fencing: if a stale reservation was reclaimed by a
-- newer request while the original owner was still running, the old owner's
-- completion must not overwrite the new owner's pending row.
-- name: CompleteAPIIdempotencyKey :execrows
UPDATE api_idempotency_keys SET status = ?, response = ?, response_headers = ?
WHERE token_id = ? AND key = ? AND created_at = ? AND status = 0;

-- Atomic reservation reclaim: one conditional UPDATE instead of a
-- delete-then-insert pair, which two concurrent requests could both win and
-- double-execute the write. Reclaims either an orphaned pending row (older
-- than stale_before) or an expired completed row (older than expired_before).
-- Rows affected 1 means the caller now owns the pending reservation; 0 means
-- someone else reclaimed or completed it first.
-- name: ReclaimAPIIdempotencyKey :execrows
UPDATE api_idempotency_keys
SET created_at = :now_unix, request_hash = :request_hash, status = 0, response = '', response_headers = '{}'
WHERE token_id = :token_id AND key = :key
  AND ((status = 0 AND created_at < :stale_before) OR (status != 0 AND created_at < :expired_before));

-- name: DeleteAPIIdempotencyKey :exec
DELETE FROM api_idempotency_keys WHERE token_id = ? AND key = ? AND created_at = ?;

-- name: DeleteExpiredAPIIdempotencyKeys :execrows
DELETE FROM api_idempotency_keys WHERE created_at < ?;

-- Jobs list for the API: only the article-centric kinds the API itself
-- enqueues are visible (import payloads can carry feed credentials or local
-- paths, export/misc payloads are an internal concern), so the kind filter
-- is part of the SQL rather than a post-filter that would break pagination.
-- Passing an empty status returns all statuses.
-- name: ListAPIJobRuns :many
SELECT * FROM job_runs
WHERE kind IN ('publish_article', 'send_newsletter', 'crosspost', 'fetch_social_comments')
  AND (CAST(sqlc.arg(status) AS TEXT) = '' OR status = CAST(sqlc.arg(status) AS TEXT))
ORDER BY id DESC LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountAPIJobRuns :one
SELECT COUNT(*) FROM job_runs
WHERE kind IN ('publish_article', 'send_newsletter', 'crosspost', 'fetch_social_comments')
  AND (CAST(sqlc.arg(status) AS TEXT) = '' OR status = CAST(sqlc.arg(status) AS TEXT));


-- API article list: the admin filters plus updated_at >= since (0 disables
-- it). Cursor pagination is offset-based behind an opaque cursor; the four
-- sort variants are separate because sqlc cannot parameterize ORDER BY.
-- name: ListAPIArticlesCreatedDesc :many
SELECT * FROM articles
WHERE (CAST(sqlc.arg(status_filter) AS INTEGER) = -1 OR status = CAST(sqlc.arg(status_filter) AS INTEGER))
  AND (CAST(sqlc.arg(search_like) AS TEXT) = '' OR like(CAST(sqlc.arg(search_like) AS TEXT), title, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), slug, '\')
       OR like(CAST(sqlc.arg(search_like) AS TEXT), description, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), content_html, '\'))
  AND (CAST(sqlc.arg(tag) AS TEXT) = '' OR EXISTS (
       SELECT 1 FROM article_tags JOIN tags ON tags.id = article_tags.tag_id
       WHERE article_tags.article_id = articles.id AND tags.name = CAST(sqlc.arg(tag) AS TEXT)))
  AND (CAST(sqlc.arg(untagged) AS INTEGER) = 0 OR NOT EXISTS (
       SELECT 1 FROM article_tags WHERE article_tags.article_id = articles.id))
  AND updated_at >= CAST(sqlc.arg(since) AS INTEGER)
ORDER BY created_at DESC, id DESC LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: ListAPIArticlesCreatedAsc :many
SELECT * FROM articles
WHERE (CAST(sqlc.arg(status_filter) AS INTEGER) = -1 OR status = CAST(sqlc.arg(status_filter) AS INTEGER))
  AND (CAST(sqlc.arg(search_like) AS TEXT) = '' OR like(CAST(sqlc.arg(search_like) AS TEXT), title, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), slug, '\')
       OR like(CAST(sqlc.arg(search_like) AS TEXT), description, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), content_html, '\'))
  AND (CAST(sqlc.arg(tag) AS TEXT) = '' OR EXISTS (
       SELECT 1 FROM article_tags JOIN tags ON tags.id = article_tags.tag_id
       WHERE article_tags.article_id = articles.id AND tags.name = CAST(sqlc.arg(tag) AS TEXT)))
  AND (CAST(sqlc.arg(untagged) AS INTEGER) = 0 OR NOT EXISTS (
       SELECT 1 FROM article_tags WHERE article_tags.article_id = articles.id))
  AND updated_at >= CAST(sqlc.arg(since) AS INTEGER)
ORDER BY created_at ASC, id ASC LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: ListAPIArticlesUpdatedDesc :many
SELECT * FROM articles
WHERE (CAST(sqlc.arg(status_filter) AS INTEGER) = -1 OR status = CAST(sqlc.arg(status_filter) AS INTEGER))
  AND (CAST(sqlc.arg(search_like) AS TEXT) = '' OR like(CAST(sqlc.arg(search_like) AS TEXT), title, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), slug, '\')
       OR like(CAST(sqlc.arg(search_like) AS TEXT), description, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), content_html, '\'))
  AND (CAST(sqlc.arg(tag) AS TEXT) = '' OR EXISTS (
       SELECT 1 FROM article_tags JOIN tags ON tags.id = article_tags.tag_id
       WHERE article_tags.article_id = articles.id AND tags.name = CAST(sqlc.arg(tag) AS TEXT)))
  AND (CAST(sqlc.arg(untagged) AS INTEGER) = 0 OR NOT EXISTS (
       SELECT 1 FROM article_tags WHERE article_tags.article_id = articles.id))
  AND updated_at >= CAST(sqlc.arg(since) AS INTEGER)
ORDER BY updated_at DESC, id DESC LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: ListAPIArticlesUpdatedAsc :many
SELECT * FROM articles
WHERE (CAST(sqlc.arg(status_filter) AS INTEGER) = -1 OR status = CAST(sqlc.arg(status_filter) AS INTEGER))
  AND (CAST(sqlc.arg(search_like) AS TEXT) = '' OR like(CAST(sqlc.arg(search_like) AS TEXT), title, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), slug, '\')
       OR like(CAST(sqlc.arg(search_like) AS TEXT), description, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), content_html, '\'))
  AND (CAST(sqlc.arg(tag) AS TEXT) = '' OR EXISTS (
       SELECT 1 FROM article_tags JOIN tags ON tags.id = article_tags.tag_id
       WHERE article_tags.article_id = articles.id AND tags.name = CAST(sqlc.arg(tag) AS TEXT)))
  AND (CAST(sqlc.arg(untagged) AS INTEGER) = 0 OR NOT EXISTS (
       SELECT 1 FROM article_tags WHERE article_tags.article_id = articles.id))
  AND updated_at >= CAST(sqlc.arg(since) AS INTEGER)
ORDER BY updated_at ASC, id ASC LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountAPIArticles :one
SELECT COUNT(*) FROM articles
WHERE (CAST(sqlc.arg(status_filter) AS INTEGER) = -1 OR status = CAST(sqlc.arg(status_filter) AS INTEGER))
  AND (CAST(sqlc.arg(search_like) AS TEXT) = '' OR like(CAST(sqlc.arg(search_like) AS TEXT), title, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), slug, '\')
       OR like(CAST(sqlc.arg(search_like) AS TEXT), description, '\') OR like(CAST(sqlc.arg(search_like) AS TEXT), content_html, '\'))
  AND (CAST(sqlc.arg(tag) AS TEXT) = '' OR EXISTS (
       SELECT 1 FROM article_tags JOIN tags ON tags.id = article_tags.tag_id
       WHERE article_tags.article_id = articles.id AND tags.name = CAST(sqlc.arg(tag) AS TEXT)))
  AND (CAST(sqlc.arg(untagged) AS INTEGER) = 0 OR NOT EXISTS (
       SELECT 1 FROM article_tags WHERE article_tags.article_id = articles.id))
  AND updated_at >= CAST(sqlc.arg(since) AS INTEGER);

-- Tag list for agents: count only published articles.
-- name: ListTagsWithPublishedArticleCount :many
SELECT tags.*, COUNT(articles.id) AS published_articles_total
FROM tags
LEFT JOIN article_tags ON article_tags.tag_id = tags.id
LEFT JOIN articles ON articles.id = article_tags.article_id AND articles.status = 1
GROUP BY tags.id
ORDER BY tags.name;

-- name: GetLatestJobRunID :one
SELECT id FROM job_runs ORDER BY id DESC LIMIT 1;

-- Jobs affecting one article, used to report the asynchronous effects a write
-- just enqueued. SQLite json_extract accepts the JSON payloads the enqueuer writes.
-- name: ListJobRunsForArticleAfter :many
SELECT * FROM job_runs
WHERE id > sqlc.arg(after_id)
  AND kind IN ('publish_article', 'send_newsletter', 'crosspost', 'fetch_social_comments')
  AND json_extract(payload, '$.article_id') = CAST(sqlc.arg(article_id) AS INTEGER)
ORDER BY id;

-- name: GetJobRunByID :one
SELECT * FROM job_runs WHERE id = ?;

-- name: CountOriginalFiles :one
SELECT COUNT(*) FROM files WHERE variant_of IS NULL;

-- Recently stored originals (variants hidden), newest first.
-- name: ListRecentOriginalFiles :many
SELECT * FROM files WHERE variant_of IS NULL ORDER BY id DESC LIMIT ? OFFSET ?;

-- name: ListAllCrossposts :many
SELECT platform, enabled FROM crossposts ORDER BY platform;

-- Bump updated_at and lock_version when batch add_tags mutates an article's
-- tag list without rewriting the article row, keeping the API ETag honest.
-- name: TouchArticleByID :exec
UPDATE articles SET updated_at = ?, lock_version = lock_version + 1 WHERE id = ?;
