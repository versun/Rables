package httpd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"rables/internal/db/query"
	"rables/internal/jobs"
)

// Regression tests for the review findings on the /api/v1 write-safety
// contract: scope boundaries, jobs exposure, dry-run purity, idempotency
// atomicity, optimistic locking and upsert canonicalization.

func createAPIArticle(t *testing.T, h http.Handler, token, title string) map[string]any {
	t.Helper()
	rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles", token, map[string]any{
		"title": title, "content_markdown": "body",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create article status = %d body=%s", rec.Code, rec.Body.String())
	}
	return decodeAPIResponse(t, rec)
}

func TestAPIFetchCommentsRequiresWriteScope(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	readToken := createTestAPIToken(t, s, apiScopeRead)
	writeToken := createTestAPIToken(t, s, apiScopeWrite)
	article := createAPIArticle(t, h, writeToken, "fetch scope")
	id := int64(article["id"].(float64))

	rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles/"+itoa64(id)+"/fetch_comments", readToken, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read token fetch_comments status = %d, want 403 body=%s", rec.Code, rec.Body.String())
	}
	if got := apiErrorCode(t, rec); got != "forbidden_scope" {
		t.Errorf("error code = %q, want forbidden_scope", got)
	}
	// No job may have been enqueued by the rejected call.
	count, err := s.Q.CountAPIJobRuns(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("job count after rejected fetch_comments = %d, want 0", count)
	}

	// A write token reaches the handler (which then reports the missing
	// social posts rather than a scope error).
	rec = apiRequest(t, h, http.MethodPost, "/api/v1/articles/"+itoa64(id)+"/fetch_comments", writeToken, nil)
	if rec.Code == http.StatusForbidden {
		t.Errorf("write token fetch_comments status = %d, must not be 403", rec.Code)
	}
}

func TestAPIJobsScopeAndExposure(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	readToken := createTestAPIToken(t, s, apiScopeRead)
	writeToken := createTestAPIToken(t, s, apiScopeWrite)
	now := time.Now().Unix()

	rec := apiRequest(t, h, http.MethodGet, "/api/v1/jobs", readToken, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read token jobs list status = %d, want 403 body=%s", rec.Code, rec.Body.String())
	}
	rec = apiRequest(t, h, http.MethodGet, "/api/v1/jobs/1", readToken, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read token job show status = %d, want 403 body=%s", rec.Code, rec.Body.String())
	}

	// An import job whose payload carries feed credentials must be invisible:
	// neither in the list nor by direct id, even to a write token.
	secretURL := "https://user:secret-pass@example.com/private-feed.xml"
	importID, err := s.Enqueuer().Enqueue(context.Background(), "import_rss", map[string]any{"url": secretURL}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// A crosspost job with an extra non-allowlisted key: the job is visible,
	// but the extra key must be filtered out of the payload.
	crosspostID, err := s.Enqueuer().Enqueue(context.Background(), "crosspost", map[string]any{
		"article_id": 7, "platform": "mastodon", "requested_at": now, "access_token": "must-not-leak",
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	rec = apiRequest(t, h, http.MethodGet, "/api/v1/jobs", writeToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("write token jobs list status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, secretURL) || strings.Contains(body, "import_rss") {
		t.Errorf("jobs list leaks import job: %s", body)
	}
	if strings.Contains(body, "must-not-leak") || strings.Contains(body, "access_token") {
		t.Errorf("jobs list leaks non-allowlisted payload keys: %s", body)
	}
	list := decodeAPIResponse(t, rec)
	if list["total"].(float64) != 1 {
		t.Errorf("jobs list total = %v, want exactly the crosspost job", list["total"])
	}
	data, _ := list["data"].([]any)
	if len(data) == 1 {
		job := data[0].(map[string]any)
		payload, _ := job["payload"].(map[string]any)
		if payload["article_id"].(float64) != 7 || payload["platform"] != "mastodon" {
			t.Errorf("payload lost allowlisted keys: %#v", payload)
		}
		if len(payload) != 3 {
			t.Errorf("payload has unexpected keys: %#v", payload)
		}
	}

	rec = apiRequest(t, h, http.MethodGet, "/api/v1/jobs/"+itoa64(importID), writeToken, nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("import job show status = %d, want 404 body=%s", rec.Code, rec.Body.String())
	}
	rec = apiRequest(t, h, http.MethodGet, "/api/v1/jobs/"+itoa64(crosspostID), writeToken, nil)
	if rec.Code != http.StatusOK {
		t.Errorf("crosspost job show status = %d, want 200 body=%s", rec.Code, rec.Body.String())
	}
}

func TestAPIBatchAddTagsDryRunCreatesNothing(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)
	article := createAPIArticle(t, h, token, "batch dry run")
	id := int64(article["id"].(float64))

	rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles/batch?dry_run=true", token, map[string]any{
		"action": "add_tags", "ids": []int64{id}, "tags": []string{"dry-created"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("batch dry-run status = %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := s.Q.GetTagByLowerName(context.Background(), "dry-created"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("dry run created the tag: err=%v", err)
	}
}

func TestAPIUpsertRejectsNonCanonicalSlug(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)

	rec := apiRequest(t, h, http.MethodPut, "/api/v1/articles/by-slug/foo.bar", token, map[string]any{
		"title": "dirty slug", "content_markdown": "body",
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("dirty slug upsert status = %d, want 422 body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "foobar") {
		t.Errorf("error should hint at the normalized form: %s", rec.Body.String())
	}
	// Nothing was created under either spelling.
	if _, err := s.Q.GetAdminArticleBySlug(context.Background(), nullSlug("foobar")); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("article created despite rejection: err=%v", err)
	}

	// The canonical form round-trips: create once, update on repeat.
	rec = apiRequest(t, h, http.MethodPut, "/api/v1/articles/by-slug/foobar", token, map[string]any{
		"title": "clean slug", "content_markdown": "v1",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("clean upsert create status = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = apiRequest(t, h, http.MethodPut, "/api/v1/articles/by-slug/foobar", token, map[string]any{
		"title": "clean slug", "content_markdown": "v2",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("clean upsert repeat status = %d, want 200 body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeAPIResponse(t, rec)["content_markdown"]; got != "v2" {
		t.Errorf("repeat upsert did not update: content_markdown=%v", got)
	}
}

func TestAPICommentsIncludeRealParentID(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)
	article := createAPIArticle(t, h, token, "comments parent")
	id := int64(article["id"].(float64))
	now := time.Now().Unix()

	parent, err := s.Q.CreateComment(context.Background(), query.CreateCommentParams{
		CommentableType: sql.NullString{String: "Article", Valid: true},
		CommentableID:   sql.NullInt64{Int64: id, Valid: true},
		AuthorName:      "parent author", Content: "parent", Status: 1,
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("create parent comment: %v", err)
	}
	if _, err := s.Q.CreateComment(context.Background(), query.CreateCommentParams{
		CommentableType: sql.NullString{String: "Article", Valid: true},
		CommentableID:   sql.NullInt64{Int64: id, Valid: true},
		ParentID:        sql.NullInt64{Int64: parent.ID, Valid: true},
		AuthorName:      "child author", Content: "child", Status: 1,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create child comment: %v", err)
	}

	rec := apiRequest(t, h, http.MethodGet, "/api/v1/articles/"+itoa64(id)+"?include=comments", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("show status = %d body=%s", rec.Code, rec.Body.String())
	}
	comments, _ := decodeAPIResponse(t, rec)["comments"].([]any)
	if len(comments) != 2 {
		t.Fatalf("comments len = %d, want 2", len(comments))
	}
	byContent := map[string]map[string]any{}
	for _, c := range comments {
		obj := c.(map[string]any)
		byContent[obj["content"].(string)] = obj
	}
	if byContent["parent"]["parent_id"] != nil {
		t.Errorf("top-level comment parent_id = %#v, want null", byContent["parent"]["parent_id"])
	}
	if got, want := byContent["child"]["parent_id"], float64(parent.ID); got != want {
		t.Errorf("child comment parent_id = %#v, want %v", got, want)
	}
}

func TestAPIIdempotencyReplayRestoresETag(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)

	newReq := func() *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{"title": "etag replay", "content_markdown": "body"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/articles", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", "etag-replay-1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	first := newReq()
	if first.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", first.Code, first.Body.String())
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("first response missing ETag")
	}
	replay := newReq()
	if replay.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("second response is not a replay; headers=%v", replay.Header())
	}
	if got := replay.Header().Get("ETag"); got != etag {
		t.Errorf("replayed ETag = %q, want original %q — clients cannot chain If-Match off a replay without it", got, etag)
	}
}

func TestAPIIdempotencyInProgressAndStaleReclaim(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)

	// Simulate a live in-flight request: a fresh pending row for the exact
	// request hash the client will send.
	body := map[string]any{"title": "in flight", "content_markdown": "body"}
	raw, _ := json.Marshal(body)
	sum := sha256Hex(raw)
	requestHash := "POST /api/v1/articles " + sum
	tokRow, err := s.Q.GetActiveAPITokenByHash(context.Background(), sha256Hex([]byte(token)))
	if err != nil {
		t.Fatal(err)
	}
	seededAt := int64(0)
	pending := func(createdAt int64) {
		if err := s.Q.ReserveAPIIdempotencyKey(context.Background(), query.ReserveAPIIdempotencyKeyParams{
			TokenID: tokRow.ID, Key: "race-key", RequestHash: requestHash, CreatedAt: createdAt,
		}); err != nil {
			t.Fatalf("seed pending reservation: %v", err)
		}
		seededAt = createdAt
	}
	pending(time.Now().Unix())

	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/articles", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", "race-key")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := post()
	if rec.Code != http.StatusConflict {
		t.Fatalf("in-progress duplicate status = %d, want 409 body=%s", rec.Code, rec.Body.String())
	}
	if got := apiErrorCode(t, rec); got != "idempotency_in_progress" {
		t.Errorf("error code = %q, want idempotency_in_progress", got)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("in-progress response missing Retry-After")
	}

	// A stale pending row (owner died) is reclaimed: the write executes.
	if err := s.Q.DeleteAPIIdempotencyKey(context.Background(), query.DeleteAPIIdempotencyKeyParams{TokenID: tokRow.ID, Key: "race-key", CreatedAt: seededAt}); err != nil {
		t.Fatal(err)
	}
	pending(time.Now().Add(-11 * time.Minute).Unix())
	rec = post()
	if rec.Code != http.StatusCreated {
		t.Fatalf("stale-reclaim status = %d, want 201 body=%s", rec.Code, rec.Body.String())
	}
}

// runConcurrently fires n copies of fn at once and collects their status
// codes, roughly modeling two agents racing the same write.
func runConcurrently(t *testing.T, n int, fn func() int) []int {
	t.Helper()
	start := make(chan struct{})
	statuses := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			statuses[idx] = fn()
		}(i)
	}
	close(start)
	wg.Wait()
	return statuses
}

func countStatus(statuses []int, want int) int {
	n := 0
	for _, s := range statuses {
		if s == want {
			n++
		}
	}
	return n
}

// Two concurrent requests with the same Idempotency-Key must never both
// execute the write. Before the reservation fix both passed the lookup,
// both wrote, and INSERT OR IGNORE merely dropped the second record.
func TestAPIIdempotencyConcurrentSameKey(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)
	raw, _ := json.Marshal(map[string]any{"title": "raced write", "content_markdown": "body"})

	bodies := make([]string, 2)
	statuses := make([]int, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodPost, "/api/v1/articles", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Idempotency-Key", "race-same-key")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			statuses[idx] = rec.Code
			bodies[idx] = rec.Body.String()
		}(i)
	}
	close(start)
	wg.Wait()

	// The invariant that matters: the write executes exactly once. Valid
	// outcomes are 201+409 (truly simultaneous) or 201+201 where the second
	// response is a byte-identical replay of the first (the loser arrived
	// after the winner completed — sequential retry semantics).
	count, err := s.Q.CountAPIArticles(context.Background(), query.CountAPIArticlesParams{StatusFilter: -1, SearchLike: likeTerm("raced write")})
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("articles created = %d, want exactly 1 (statuses=%v) — the idempotency race duplicated the write", count, statuses)
	}
	for _, status := range statuses {
		if status != http.StatusCreated && status != http.StatusConflict {
			t.Errorf("unexpected status %d in %v", status, statuses)
		}
	}
	if countStatus(statuses, http.StatusCreated) == 2 && bodies[0] != bodies[1] {
		t.Errorf("both responses are 201 but differ — not a faithful replay:\n%s\n%s", bodies[0], bodies[1])
	}
}

// Two concurrent PATCHes carrying the same ETag model the classic lost-update
// race. Exactly one may win; the loser must get 409 (or in the worst case a
// transient error) but never silently overwrite — and the stored content must
// be one of the two submissions, not a merge artifact.
func TestAPIIfMatchConcurrentLostUpdate(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)
	article := createAPIArticle(t, h, token, "lost update race")
	id := int64(article["id"].(float64))

	rec := apiRequest(t, h, http.MethodGet, "/api/v1/articles/"+itoa64(id), token, nil)
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("GET missing ETag")
	}

	patch := func(markdown string) int {
		raw, _ := json.Marshal(map[string]any{"content_markdown": markdown})
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/articles/"+itoa64(id), bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Match", etag)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	statuses := runConcurrently(t, 2, func() int { return patch("loser-or-winner") })

	if countStatus(statuses, http.StatusOK) != 1 {
		t.Errorf("successful patches = %d, want exactly 1 (statuses=%v)", countStatus(statuses, http.StatusOK), statuses)
	}
	// The loser must not be a silent success. Ideal is a clean 409; expose the
	// statuses loudly if it is anything else so the failure mode is visible.
	for _, status := range statuses {
		if status != http.StatusOK && status != http.StatusConflict {
			t.Errorf("loser status = %d, want 409 conflict (statuses=%v)", status, statuses)
		}
	}
}

func TestAPIIfMatchOnDeleteAndTags(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)

	// Trash-delete honors If-Match.
	article := createAPIArticle(t, h, token, "delete me")
	id := int64(article["id"].(float64))
	rec := apiRequest(t, h, http.MethodGet, "/api/v1/articles/"+itoa64(id), token, nil)
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("GET missing ETag")
	}
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/articles/"+itoa64(id), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-Match", `"999"`)
	stale := httptest.NewRecorder()
	h.ServeHTTP(stale, req)
	if stale.Code != http.StatusConflict {
		t.Fatalf("stale delete status = %d, want 409 body=%s", stale.Code, stale.Body.String())
	}
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/articles/"+itoa64(id), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-Match", etag)
	fresh := httptest.NewRecorder()
	h.ServeHTTP(fresh, req)
	if fresh.Code != http.StatusOK {
		t.Fatalf("fresh delete status = %d body=%s", fresh.Code, fresh.Body.String())
	}

	// Tag rename/delete honor If-Match the same way.
	rec = apiRequest(t, h, http.MethodPost, "/api/v1/tags", token, map[string]any{"name": "versioned"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("tag create status = %d body=%s", rec.Code, rec.Body.String())
	}
	tagID := int64(decodeAPIResponse(t, rec)["id"].(float64))
	tagETag := rec.Header().Get("ETag")
	raw, _ := json.Marshal(map[string]any{"name": "versioned two"})
	req = httptest.NewRequest(http.MethodPatch, "/api/v1/tags/"+itoa64(tagID), bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-Match", `"999"`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale tag rename status = %d, want 409 body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPatch, "/api/v1/tags/"+itoa64(tagID), bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-Match", tagETag)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("fresh tag rename status = %d body=%s", rec.Code, rec.Body.String())
	}
	// The rename itself bumped the version: the original tag ETag is stale now.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/tags/"+itoa64(tagID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-Match", tagETag)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete with pre-rename etag status = %d, want 409 body=%s", rec.Code, rec.Body.String())
	}
}

func TestAPIDryRunAndEdgeCaseFixes(t *testing.T) {
	t.Run("permanent delete dry_run enforces If-Match", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		fullToken := createTestAPIToken(t, s, apiScopeFull)
		article := createAPIArticle(t, h, fullToken, "perm dry match")
		id := int64(article["id"].(float64))
		slug := article["slug"].(string)

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/articles/"+itoa64(id)+"?permanent=true&confirm="+slug+"&dry_run=true", nil)
		req.Header.Set("Authorization", "Bearer "+fullToken)
		req.Header.Set("If-Match", `"999"`)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("permanent dry-run with stale If-Match status = %d, want 409 body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("tag rename dry_run rejects duplicate name", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		token := createTestAPIToken(t, s, apiScopeWrite)
		rec := apiRequest(t, h, http.MethodPost, "/api/v1/tags", token, map[string]any{"name": "Alpha"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create alpha: %d %s", rec.Code, rec.Body.String())
		}
		rec = apiRequest(t, h, http.MethodPost, "/api/v1/tags", token, map[string]any{"name": "Beta"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create beta: %d %s", rec.Code, rec.Body.String())
		}
		betaID := int64(decodeAPIResponse(t, rec)["id"].(float64))

		rec = apiRequest(t, h, http.MethodPatch, "/api/v1/tags/"+itoa64(betaID)+"?dry_run=true", token, map[string]any{"name": "alpha"})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("duplicate rename dry-run status = %d, want 422 body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("upsert rejects If-Match on missing slug and rejects blank slug", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		token := createTestAPIToken(t, s, apiScopeWrite)

		raw, _ := json.Marshal(map[string]any{"title": "Nope", "content_markdown": "body"})
		req := httptest.NewRequest(http.MethodPut, "/api/v1/articles/by-slug/missing-slug", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Match", `"0"`)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("upsert with If-Match on missing slug = %d, want 409 body=%s", rec.Code, rec.Body.String())
		}

		rec = apiRequest(t, h, http.MethodPut, "/api/v1/articles/by-slug/%20%20", token, map[string]any{"title": "Blank", "content_markdown": "body"})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("upsert blank slug = %d, want 422 body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("patch rejects switching content_type without body", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		token := createTestAPIToken(t, s, apiScopeWrite)
		article := createAPIArticle(t, h, token, "switch ct")
		id := int64(article["id"].(float64))

		rec := apiRequest(t, h, http.MethodPatch, "/api/v1/articles/"+itoa64(id), token, map[string]any{"content_type": "html"})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("switch content_type without body = %d, want 422 body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("crosspost deduplicates platforms and skips xiaohongshu", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		fullToken := createTestAPIToken(t, s, apiScopeFull)
		enableCrosspost(t, s, "mastodon")
		enableCrosspost(t, s, "xiaohongshu")

		rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles", fullToken, map[string]any{
			"title": "Crosspost dedupe", "content_markdown": "body", "status": "publish",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create published = %d body=%s", rec.Code, rec.Body.String())
		}
		id := int64(decodeAPIResponse(t, rec)["id"].(float64))

		rec = apiRequest(t, h, http.MethodPost, "/api/v1/articles/"+itoa64(id)+"/crosspost", fullToken, map[string]any{
			"platforms": []string{"mastodon", "mastodon", "xiaohongshu"},
		})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("crosspost status = %d body=%s", rec.Code, rec.Body.String())
		}
		out := decodeAPIResponse(t, rec)
		jobsOut, _ := out["jobs"].([]any)
		if len(jobsOut) != 1 {
			t.Errorf("enqueued jobs = %d, want 1 (deduped mastodon, skipped xiaohongshu); out=%#v", len(jobsOut), out)
		}
		skipped, _ := out["skipped"].(map[string]any)
		if skipped["xiaohongshu"] == nil {
			t.Errorf("expected xiaohongshu in skipped, got %#v", skipped)
		}
	})

	t.Run("trashing scheduled article cancels queued publish job", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		token := createTestAPIToken(t, s, apiScopeWrite)
		article := createAPIArticle(t, h, token, "trash scheduled")
		id := int64(article["id"].(float64))
		future := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

		rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles/"+itoa64(id)+"/schedule", token, map[string]any{"scheduled_at": future})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("schedule status = %d body=%s", rec.Code, rec.Body.String())
		}
		rec = apiRequest(t, h, http.MethodDelete, "/api/v1/articles/"+itoa64(id), token, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("trash status = %d body=%s", rec.Code, rec.Body.String())
		}
		runs, err := s.Q.ListQueuedJobRunsByKind(context.Background(), jobs.KindPublishArticle)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 0 {
			t.Errorf("queued publish_article jobs after trash = %d, want 0", len(runs))
		}
	})

	t.Run("batch dry_run checks distribution scope and rejects blank tags", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		fullToken := createTestAPIToken(t, s, apiScopeFull)
		writeToken := createTestAPIToken(t, s, apiScopeWrite)
		article := createAPIArticle(t, h, fullToken, "batch scope")
		id := int64(article["id"].(float64))
		future := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

		rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles/"+itoa64(id)+"/schedule", fullToken, map[string]any{
			"scheduled_at": future, "send_newsletter": true,
		})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("schedule status = %d body=%s", rec.Code, rec.Body.String())
		}
		rec = apiRequest(t, h, http.MethodPost, "/api/v1/articles/batch?dry_run=true", writeToken, map[string]any{
			"action": "publish", "ids": []int64{id},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("batch dry-run status = %d body=%s", rec.Code, rec.Body.String())
		}
		results, _ := decodeAPIResponse(t, rec)["results"].([]any)
		if len(results) != 1 || results[0].(map[string]any)["error"] != "forbidden_scope" {
			t.Errorf("expected forbidden_scope in dry-run results, got %#v", results)
		}

		rec = apiRequest(t, h, http.MethodPost, "/api/v1/articles/batch", writeToken, map[string]any{
			"action": "add_tags", "ids": []int64{id}, "tags": []string{"  ", ""},
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("blank add_tags status = %d, want 422 body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("idempotency dry_run does not burn key and expired key can be reused", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		token := createTestAPIToken(t, s, apiScopeWrite)

		send := func(target, key string, body map[string]any) *httptest.ResponseRecorder {
			raw, _ := json.Marshal(body)
			req := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Idempotency-Key", key)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}

		// Dry run with Idempotency-Key must not write to api_idempotency_keys.
		dry := send("/api/v1/articles?dry_run=true", "dry-key", map[string]any{"title": "Dry", "content_markdown": "body"})
		if dry.Code != http.StatusOK {
			t.Fatalf("dry status = %d body=%s", dry.Code, dry.Body.String())
		}
		real := send("/api/v1/articles", "dry-key", map[string]any{"title": "Dry", "content_markdown": "body"})
		if real.Code != http.StatusCreated {
			t.Fatalf("real write after dry_run with same key = %d, want 201 body=%s", real.Code, real.Body.String())
		}

		// Expired (>24h) completed key can be reused with a new payload.
		tokRow, err := s.Q.GetActiveAPITokenByHash(context.Background(), sha256Hex([]byte(token)))
		if err != nil {
			t.Fatal(err)
		}
		oldAt := time.Now().Add(-25 * time.Hour).Unix()
		if _, err := s.DB.ExecContext(context.Background(),
			`INSERT INTO api_idempotency_keys (token_id, key, request_hash, status, response, response_headers, created_at) VALUES (?, ?, ?, 201, '{}', '{}', ?)`,
			tokRow.ID, "expired-key", "POST /api/v1/articles oldhash", oldAt); err != nil {
			t.Fatal(err)
		}
		reused := send("/api/v1/articles", "expired-key", map[string]any{"title": "After expiry", "content_markdown": "body"})
		if reused.Code != http.StatusCreated {
			t.Fatalf("reusing expired idempotency key status = %d, want 201 body=%s", reused.Code, reused.Body.String())
		}

		// Stale (>10m) orphaned pending reservation can also be reclaimed with a
		// different payload instead of returning 422 forever.
		staleAt := time.Now().Add(-11 * time.Minute).Unix()
		if err := s.Q.ReserveAPIIdempotencyKey(context.Background(), query.ReserveAPIIdempotencyKeyParams{
			TokenID: tokRow.ID, Key: "stale-pending-diff", RequestHash: "POST /api/v1/articles otherhash", CreatedAt: staleAt,
		}); err != nil {
			t.Fatal(err)
		}
		reclaimed := send("/api/v1/articles", "stale-pending-diff", map[string]any{"title": "After stale pending", "content_markdown": "body"})
		if reclaimed.Code != http.StatusCreated {
			t.Fatalf("reclaiming stale pending key with new payload status = %d, want 201 body=%s", reclaimed.Code, reclaimed.Body.String())
		}
	})

	t.Run("patch allows clearing scheduled_at with empty string", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		token := createTestAPIToken(t, s, apiScopeWrite)
		article := createAPIArticle(t, h, token, "patch unschedule")
		id := int64(article["id"].(float64))
		future := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

		rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles/"+itoa64(id)+"/schedule", token, map[string]any{"scheduled_at": future})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("schedule status = %d body=%s", rec.Code, rec.Body.String())
		}
		rec = apiRequest(t, h, http.MethodPatch, "/api/v1/articles/"+itoa64(id), token, map[string]any{
			"status": "draft", "scheduled_at": "",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("patch to draft status = %d body=%s", rec.Code, rec.Body.String())
		}
		if got := decodeAPIResponse(t, rec)["scheduled_at"]; got != nil {
			t.Errorf("scheduled_at after clearing = %#v, want nil", got)
		}
	})

	t.Run("batch add_tags bumps article ETag", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		token := createTestAPIToken(t, s, apiScopeWrite)
		article := createAPIArticle(t, h, token, "batch tag etag")
		id := int64(article["id"].(float64))

		before := apiRequest(t, h, http.MethodGet, "/api/v1/articles/"+itoa64(id), token, nil)
		etag1 := before.Header().Get("ETag")
		rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles/batch", token, map[string]any{
			"action": "add_tags", "ids": []int64{id}, "tags": []string{"bumped"},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("batch add_tags status = %d body=%s", rec.Code, rec.Body.String())
		}
		after := apiRequest(t, h, http.MethodGet, "/api/v1/articles/"+itoa64(id), token, nil)
		etag2 := after.Header().Get("ETag")
		if etag2 == "" || etag2 == etag1 {
			t.Errorf("ETag did not advance after batch add_tags: before=%q after=%q", etag1, etag2)
		}
	})

	t.Run("apiStatusWriter unwraps and apiNextCursor avoids int64 overflow", func(t *testing.T) {
		base := httptest.NewRecorder()
		sw := &apiStatusWriter{ResponseWriter: base, status: http.StatusOK}
		if sw.Unwrap() != base {
			t.Errorf("apiStatusWriter.Unwrap() did not return underlying writer")
		}
		if got := apiNextCursor(math.MaxInt64-5, 50, math.MaxInt64); got != "" {
			t.Errorf("apiNextCursor overflowed and returned %q, want empty", got)
		}
	})

	t.Run("idempotency finalize and release succeed even after request context cancels", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		token := createTestAPIToken(t, s, apiScopeWrite)
		tokRow, err := s.Q.GetActiveAPITokenByHash(context.Background(), sha256Hex([]byte(token)))
		if err != nil {
			t.Fatal(err)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		stamp := time.Now().Unix()
		if err := s.Q.ReserveAPIIdempotencyKey(context.Background(), query.ReserveAPIIdempotencyKeyParams{
			TokenID: tokRow.ID, Key: "cancel-finalize", RequestHash: "h1", CreatedAt: stamp,
		}); err != nil {
			t.Fatal(err)
		}
		hdr := http.Header{"Etag": []string{`"0"`}}
		s.finalizeAPIIdempotencyKey(canceledCtx, tokRow, "cancel-finalize", stamp, http.StatusCreated, []byte(`{"id":1}`), hdr)
		stored, err := s.Q.GetAPIIdempotencyKey(context.Background(), query.GetAPIIdempotencyKeyParams{TokenID: tokRow.ID, Key: "cancel-finalize"})
		if err != nil {
			t.Fatalf("lookup finalized key: %v", err)
		}
		if stored.Status != http.StatusCreated || stored.Response != `{"id":1}` {
			t.Errorf("finalized row under canceled ctx = status:%d body:%q, want 201 / {\"id\":1}", stored.Status, stored.Response)
		}

		if err := s.Q.ReserveAPIIdempotencyKey(context.Background(), query.ReserveAPIIdempotencyKeyParams{
			TokenID: tokRow.ID, Key: "cancel-release", RequestHash: "h2", CreatedAt: stamp,
		}); err != nil {
			t.Fatal(err)
		}
		s.releaseAPIIdempotencyKey(canceledCtx, tokRow.ID, "cancel-release", stamp)
		if _, err := s.Q.GetAPIIdempotencyKey(context.Background(), query.GetAPIIdempotencyKeyParams{TokenID: tokRow.ID, Key: "cancel-release"}); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("released row still present after canceled ctx: err=%v", err)
		}
	})
}
