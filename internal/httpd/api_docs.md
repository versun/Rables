# Rables Agent API guide

Base URL: `/api/v1`. Authenticate every request with
`Authorization: Bearer rbl_<token>`. Create and revoke tokens in the admin UI at
`/admin/api_tokens`; the plaintext token is shown only once.

## Safety rules for agents

1. Call `GET /api/v1` first. It returns the site URL, article route prefix,
   your token scope, and endpoint links.
2. New articles are drafts unless you explicitly send another `status`.
3. Use `dry_run=true` before publishing, scheduling, deleting, crossposting or
   sending newsletters. Dry runs validate and report effects without writing.
4. Send `Idempotency-Key` on writes that your client may retry. Reusing the key
   with a different method/URL/body returns `idempotency_mismatch`. If an
   identical request is still running, you get `409 idempotency_in_progress` —
   wait for the `Retry-After` seconds and resend; you will then receive the
   stored response (headers included, so the replayed `ETag` is usable).
5. When updating or deleting a resource you fetched earlier, send its `ETag`
   back in `If-Match`. The ETag is an optimistic-lock version that changes on
   every write; a `409 conflict` means a human or another agent changed it.
   The check is atomic with the write, so a conflict can never slip through.
6. `head_code`, `custom_css`, `tool_code`, integration credentials, SMTP and
   listmonk credentials, password changes, and whole-site import/export are
   intentionally not available through this API.

Scopes are hierarchical: `read` allows GET and preview; `write` adds article,
tag and media writes, publish/schedule, comment fetching and the jobs feed;
`full` adds irreversible or external side effects (crosspost, newsletter,
permanent delete).

## Typical write workflow

```text
GET  /api/v1
POST /api/v1/media/from_url      {"url":"https://example.com/cover.png"}
POST /api/v1/preview             {"content_markdown":"# Hello\n\n![cover](/files/...)"}
PUT  /api/v1/articles/by-slug/my-post?dry_run=true
PUT  /api/v1/articles/by-slug/my-post     (same body, with Idempotency-Key)
POST /api/v1/articles/42/publish?dry_run=true
POST /api/v1/articles/42/publish {"crosspost":[],"send_newsletter":false}
GET  /api/v1/jobs/{id}           (when the response includes jobs)
```

The jobs endpoints list only the article-centric job kinds the API itself
creates (`publish_article`, `send_newsletter`, `crosspost`,
`fetch_social_comments`) and require the write scope. Payloads are reduced to
`article_id`, `platform` and `requested_at`; jobs of other kinds (imports,
exports) answer 404 like missing ids and never appear in the list.

Article writes use the same object shape as reads. Important fields:

- `title`, `slug`, `status` (`draft`, `publish`, `schedule`, `trash`, `shared`)
- `content_markdown` or `content_html` (never both); `content_type` is inferred
  from the body field unless you send it explicitly
- `tags`: array of names; missing tags are created
- `description`, `comment`, `meta`, `source`, `scheduled_at`, `created_at`
- `crosspost`: array of `mastodon`, `twitter`, `bluesky`, `xiaohongshu`
- `send_newsletter`: boolean

`PATCH /articles/{id}` changes only fields present in the request.
`PUT /articles/by-slug/{slug}` is the preferred sync/upsert operation. The path
slug is authoritative and must already be normalized: characters in `./?#%\`
or control characters are rejected with 422, because the write pipeline would
strip them and the article would end up under a different slug than the one you
synced against — the error hint shows the normalized form to use instead.
It returns 201 when it creates and 200/202 when it updates.

Times are RFC3339. Values without a timezone are interpreted in the site time
zone. All timestamps returned by the API are UTC RFC3339.

## Lists and sparse responses

List responses use `{"data":[...],"next_cursor":"...","total":123}`. Pass
`next_cursor` back unchanged as `cursor`. `limit` is 1-100 (default 50).
Article lists support `status`, `tag`, `untagged=true`, `q`, `since`,
`sort=created_asc|created_desc|updated_asc|updated_desc`, and `fields=a,b,c`.
They omit article bodies by default. Single article reads include
`content_markdown`; add `include=html,comments,crossposts` as needed.

## Media

`POST /media` accepts multipart form-data with a `file` part.
`POST /media/from_url` accepts `{"url":"https://...","filename":"cover.png"}`.
Remote fetches are limited to 20MB and protected by SSRF checks on the original
URL and every redirect. Both return `markdown`, ready to paste into an article.

## Errors

Errors have this shape:

```json
{
  "error": {
    "code": "validation_failed",
    "message": "article validation failed",
    "fields": {"slug": "has already been taken"},
    "hint": "Choose another slug, or update the existing article.",
    "request_id": "..."
  }
}
```

Use `hint` as operational guidance for the next call. Fixed codes include
`unauthorized`, `forbidden_scope`, `not_found`, `validation_failed`,
`slug_taken`, `conflict`, `rate_limited`, `idempotency_mismatch`,
`idempotency_in_progress`, `setup_incomplete`, and `internal_error`.
