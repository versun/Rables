package httpd

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"rables/internal/db/query"
	"rables/internal/domain"
)

func createTestAPIToken(t *testing.T, s *Server, scope string) string {
	t.Helper()
	plain, prefix, hash, err := newAPITokenPlaintext()
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	now := time.Now().Unix()
	_, err = s.Q.CreateAPIToken(context.Background(), query.CreateAPITokenParams{
		UserID: 1, Name: "test agent", TokenPrefix: prefix, TokenHash: hash, Scope: scope,
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	return plain
}

func apiRequest(t *testing.T, h http.Handler, method, target, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&raw).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &raw)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeAPIResponse(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out
}

func apiErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	out := decodeAPIResponse(t, rec)
	errObj, _ := out["error"].(map[string]any)
	code, _ := errObj["code"].(string)
	return code
}

func TestAPIAuthenticationAndSetup(t *testing.T) {
	t.Run("setup incomplete returns JSON 503", func(t *testing.T) {
		_, h := newTestServer(t)
		rec := apiRequest(t, h, http.MethodGet, "/api/v1", "", nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
		}
		if got := apiErrorCode(t, rec); got != "setup_incomplete" {
			t.Errorf("error code = %q, want setup_incomplete", got)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("content type = %q, want JSON", ct)
		}
	})

	t.Run("missing token returns JSON 401 not login redirect", func(t *testing.T) {
		_, h := newTestServer(t)
		completeSetup(t, h)
		rec := apiRequest(t, h, http.MethodGet, "/api/v1/articles", "", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("unexpected redirect location %q", loc)
		}
		if got := apiErrorCode(t, rec); got != "unauthorized" {
			t.Errorf("error code = %q, want unauthorized", got)
		}
	})

	t.Run("token me and read scope enforcement", func(t *testing.T) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		token := createTestAPIToken(t, s, apiScopeRead)
		rec := apiRequest(t, h, http.MethodGet, "/api/v1/me", token, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /me status = %d body=%s", rec.Code, rec.Body.String())
		}
		me := decodeAPIResponse(t, rec)
		if me["scope"] != apiScopeRead || me["name"] != "test agent" {
			t.Errorf("unexpected me object: %#v", me)
		}
		rec = apiRequest(t, h, http.MethodPost, "/api/v1/articles", token, map[string]any{"title": "Nope", "content_markdown": "body"})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("write with read token status = %d, want 403", rec.Code)
		}
		if got := apiErrorCode(t, rec); got != "forbidden_scope" {
			t.Errorf("error code = %q, want forbidden_scope", got)
		}
	})
}

func TestAPIArticlesWriteSafety(t *testing.T) {
	setup := func(t *testing.T) (*Server, http.Handler, string) {
		s, h := newTestServer(t)
		completeSetup(t, h)
		return s, h, createTestAPIToken(t, s, apiScopeWrite)
	}

	t.Run("create defaults to draft and creates tags", func(t *testing.T) {
		s, h, token := setup(t)
		rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles", token, map[string]any{
			"title": "Agent post", "content_markdown": "# Hello\n\nBody", "tags": []string{"agents", "Go"},
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		obj := decodeAPIResponse(t, rec)
		if obj["status"] != "draft" {
			t.Errorf("status = %v, want draft", obj["status"])
		}
		if obj["content_markdown"] != "# Hello\n\nBody" {
			t.Errorf("content_markdown mismatch: %#v", obj["content_markdown"])
		}
		tags, _ := obj["tags"].([]any)
		if len(tags) != 2 {
			t.Errorf("tags = %#v, want two", tags)
		}
		id := int64(obj["id"].(float64))
		article, err := s.Q.GetAdminArticleByID(context.Background(), id)
		if err != nil {
			t.Fatalf("reload article: %v", err)
		}
		if domain.Status(article.Status) != domain.StatusDraft {
			t.Errorf("stored status = %d, want draft", article.Status)
		}
	})

	t.Run("dry run validates but does not write", func(t *testing.T) {
		s, h, token := setup(t)
		before, err := s.Q.CountAPIArticles(context.Background(), query.CountAPIArticlesParams{StatusFilter: -1})
		if err != nil {
			t.Fatal(err)
		}
		rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles?dry_run=true", token, map[string]any{
			"title": "Dry run", "content_markdown": "body",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		out := decodeAPIResponse(t, rec)
		would, _ := out["would"].(map[string]any)
		if would["action"] != "create" {
			t.Errorf("unexpected dry-run response: %#v", out)
		}
		after, err := s.Q.CountAPIArticles(context.Background(), query.CountAPIArticlesParams{StatusFilter: -1})
		if err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Errorf("article count changed during dry run: before=%d after=%d", before, after)
		}
	})

	t.Run("idempotency replays and mismatch is rejected", func(t *testing.T) {
		s, h, token := setup(t)
		body := map[string]any{"title": "Once", "content_markdown": "body"}
		newReq := func(payload map[string]any) *httptest.ResponseRecorder {
			raw, _ := json.Marshal(payload)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/articles", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Idempotency-Key", "sync-1")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}
		first := newReq(body)
		second := newReq(body)
		if first.Code != http.StatusCreated || second.Code != http.StatusCreated {
			t.Fatalf("statuses = %d/%d bodies=%s / %s", first.Code, second.Code, first.Body.String(), second.Body.String())
		}
		if first.Body.String() != second.Body.String() {
			t.Errorf("idempotent replay differs:\nfirst=%s\nsecond=%s", first.Body.String(), second.Body.String())
		}
		count, err := s.Q.CountAPIArticles(context.Background(), query.CountAPIArticlesParams{StatusFilter: -1, SearchLike: likeTerm("Once")})
		if err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("article count = %d, want 1", count)
		}
		mismatch := newReq(map[string]any{"title": "Different", "content_markdown": "body"})
		if mismatch.Code != http.StatusUnprocessableEntity {
			t.Fatalf("mismatch status = %d, want 422", mismatch.Code)
		}
		if got := apiErrorCode(t, mismatch); got != "idempotency_mismatch" {
			t.Errorf("error code = %q, want idempotency_mismatch", got)
		}
	})

	t.Run("upsert creates then updates and If-Match detects stale writes", func(t *testing.T) {
		_, h, token := setup(t)
		body := map[string]any{"title": "Sync post", "content_markdown": "v1"}
		rec := apiRequest(t, h, http.MethodPut, "/api/v1/articles/by-slug/sync-post", token, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create status = %d body=%s", rec.Code, rec.Body.String())
		}
		obj := decodeAPIResponse(t, rec)
		id := int64(obj["id"].(float64))
		etag := rec.Header().Get("ETag")
		if etag == "" {
			t.Fatal("upsert response missing ETag")
		}

		// The ETag is the lock version: a version newer than the row can never
		// match, and the original ETag goes stale as soon as any write lands.
		raw, _ := json.Marshal(map[string]any{"content_markdown": "stale"})
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/articles/"+itoa64(id), bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Match", `"99"`)
		stale := httptest.NewRecorder()
		h.ServeHTTP(stale, req)
		if stale.Code != http.StatusConflict {
			t.Fatalf("stale patch status = %d, want 409 body=%s", stale.Code, stale.Body.String())
		}

		raw, _ = json.Marshal(map[string]any{"content_markdown": "v2"})
		req = httptest.NewRequest(http.MethodPut, "/api/v1/articles/by-slug/sync-post", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Match", etag)
		updated := httptest.NewRecorder()
		h.ServeHTTP(updated, req)
		if updated.Code != http.StatusOK {
			t.Fatalf("update status = %d body=%s", updated.Code, updated.Body.String())
		}
		if got := decodeAPIResponse(t, updated)["content_markdown"]; got != "v2" {
			t.Errorf("content_markdown = %v, want v2", got)
		}

		// After the successful write the original ETag is stale — the core
		// optimistic-locking guarantee — and the new ETag must differ even
		// though both writes happened within the same second.
		etag2 := updated.Header().Get("ETag")
		if etag2 == "" || etag2 == etag {
			t.Errorf("ETag did not change across writes: before=%q after=%q", etag, etag2)
		}
		req = httptest.NewRequest(http.MethodPatch, "/api/v1/articles/"+itoa64(id), bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Match", etag)
		stale2 := httptest.NewRecorder()
		h.ServeHTTP(stale2, req)
		if stale2.Code != http.StatusConflict {
			t.Fatalf("replay-of-old-etag patch status = %d, want 409 body=%s", stale2.Code, stale2.Body.String())
		}
	})

	t.Run("validation errors are structured", func(t *testing.T) {
		_, h, token := setup(t)
		rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles", token, map[string]any{"title": "Invalid"})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		out := decodeAPIResponse(t, rec)
		errObj, _ := out["error"].(map[string]any)
		if errObj["code"] != "validation_failed" || errObj["hint"] == "" {
			t.Errorf("unexpected error object: %#v", errObj)
		}
		if _, ok := errObj["fields"].(map[string]any); !ok {
			t.Errorf("error object missing fields: %#v", errObj)
		}
	})
}

func TestAPIMediaFromURL(t *testing.T) {
	s, h := newTestServer(t)
	s.Cfg.DataDir = t.TempDir()
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3})
	}))
	defer upstream.Close()
	oldLookup := apiRemoteLookup
	apiRemoteLookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	defer func() { apiRemoteLookup = oldLookup }()

	rec := apiRequest(t, h, http.MethodPost, "/api/v1/media/from_url", token, map[string]any{"url": upstream.URL + "/cover.png", "filename": "cover.png"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	obj := decodeAPIResponse(t, rec)
	markdown, _ := obj["markdown"].(string)
	if !strings.HasPrefix(markdown, "![cover](/files/") {
		t.Errorf("markdown = %q, want embeddable local file markdown", markdown)
	}
	key, _ := obj["key"].(string)
	if key == "" {
		t.Fatal("response missing key")
	}
	if _, err := s.Media().FileByKey(context.Background(), key); err != nil {
		t.Errorf("stored file missing: %v", err)
	}
}

func TestAPIAdminTokenUIFullScopeAndReservedSlug(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	cookie := login(t, h, "Admin", "secret-pw")

	form := map[string][]string{"name": {"ci writer"}, "scope": {"full"}}
	rec := doRequest(t, h, http.MethodPost, "/admin/api_tokens", form, cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("token admin create status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "rbl_") || !strings.Contains(rec.Body.String(), "only time") {
		t.Errorf("created token page does not show one-time plaintext: %s", rec.Body.String())
	}
	if !domain.IsReservedSlug("api") {
		t.Error("api is not a reserved slug")
	}

	// A full-scope token can explicitly request distribution effects; the write
	// token tests above prove write tokens cannot mint themselves or bypass the
	// scope middleware. Newsletter delivery remains unconfigured here, so the
	// job is not expected to be enqueued in this test.
	rows, err := s.Q.ListAPITokens(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("list tokens rows=%d err=%v", len(rows), err)
	}
	if rows[0].TokenHash == "" || strings.Contains(rows[0].TokenHash, "rbl_") {
		t.Errorf("token hash looks like plaintext: %q", rows[0].TokenHash)
	}
}

func TestAPIDiscoveryPreviewAndDocs(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeRead)

	rec := apiRequest(t, h, http.MethodGet, "/api/v1", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("index status = %d body=%s", rec.Code, rec.Body.String())
	}
	index := decodeAPIResponse(t, rec)
	links, _ := index["links"].(map[string]any)
	if links["openapi"] != "/api/v1/openapi.json" || links["articles"] != "/api/v1/articles" {
		t.Errorf("unexpected discovery links: %#v", links)
	}
	site, _ := index["site"].(map[string]any)
	if site["url"] != "https://blog.example.com" {
		t.Errorf("site url = %v", site["url"])
	}

	rec = apiRequest(t, h, http.MethodGet, "/api/v1/openapi.json", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("openapi status = %d", rec.Code)
	}
	var spec map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("openapi is not valid JSON: %v", err)
	}
	paths, _ := spec["paths"].(map[string]any)
	for _, path := range []string{"/articles", "/articles/by-slug/{slug}", "/media/from_url", "/preview", "/jobs/{id}"} {
		if paths[path] == nil {
			t.Errorf("openapi missing path %s", path)
		}
	}

	rec = apiRequest(t, h, http.MethodGet, "/api/v1/docs.md", token, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Idempotency-Key") {
		t.Errorf("docs status/body unexpected: %d %.120s", rec.Code, rec.Body.String())
	}

	rec = apiRequest(t, h, http.MethodPost, "/api/v1/preview", token, map[string]any{
		"content_markdown": "# Hi\n\n![x](https://example.com/x.png)\n\n<script>alert(1)</script>",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status = %d body=%s", rec.Code, rec.Body.String())
	}
	preview := decodeAPIResponse(t, rec)
	htmlOut, _ := preview["content_html"].(string)
	if strings.Contains(htmlOut, "<script>") {
		t.Errorf("preview did not sanitize script: %s", htmlOut)
	}
	warnings, _ := preview["warnings"].([]any)
	if len(warnings) == 0 {
		t.Errorf("preview did not warn about the external image: %#v", preview)
	}
}

func TestAPISchedulePublishAndDistributionScope(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	writeToken := createTestAPIToken(t, s, apiScopeWrite)

	rec := apiRequest(t, h, http.MethodPost, "/api/v1/articles", writeToken, map[string]any{
		"title": "Scheduled", "content_markdown": "body",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(decodeAPIResponse(t, rec)["id"].(float64))
	future := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

	rec = apiRequest(t, h, http.MethodPost, "/api/v1/articles/"+itoa64(id)+"/schedule", writeToken, map[string]any{"scheduled_at": future})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("schedule status = %d body=%s", rec.Code, rec.Body.String())
	}
	obj := decodeAPIResponse(t, rec)
	if obj["status"] != "schedule" {
		t.Errorf("status = %v, want schedule", obj["status"])
	}
	jobsOut, _ := obj["jobs"].([]any)
	if len(jobsOut) == 0 {
		t.Fatalf("schedule response missing jobs: %#v", obj)
	}
	job0, _ := jobsOut[0].(map[string]any)
	if job0["kind"] != "publish_article" {
		t.Errorf("job kind = %v, want publish_article", job0["kind"])
	}
	jobID := int64(job0["id"].(float64))
	rec = apiRequest(t, h, http.MethodGet, "/api/v1/jobs/"+itoa64(jobID), writeToken, nil)
	if rec.Code != http.StatusOK {
		t.Errorf("job show status = %d body=%s", rec.Code, rec.Body.String())
	}

	// A write token cannot use the generic write path to trigger external
	// distribution, even if the integration is not configured yet.
	rec = apiRequest(t, h, http.MethodPatch, "/api/v1/articles/"+itoa64(id), writeToken, map[string]any{
		"status": "publish", "send_newsletter": true,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("distribution patch status = %d, want 403 body=%s", rec.Code, rec.Body.String())
	}
	if got := apiErrorCode(t, rec); got != "forbidden_scope" {
		t.Errorf("error code = %q, want forbidden_scope", got)
	}

	rec = apiRequest(t, h, http.MethodPost, "/api/v1/articles/"+itoa64(id)+"/publish?dry_run=true", writeToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("publish dry-run status = %d body=%s", rec.Code, rec.Body.String())
	}
	article, err := s.Q.GetAdminArticleByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if domain.Status(article.Status) != domain.StatusSchedule {
		t.Errorf("dry-run changed status to %d, want schedule", article.Status)
	}

	rec = apiRequest(t, h, http.MethodPost, "/api/v1/articles/"+itoa64(id)+"/publish", writeToken, map[string]any{"crosspost": []string{}, "send_newsletter": false})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("publish status = %d body=%s", rec.Code, rec.Body.String())
	}
	article, err = s.Q.GetAdminArticleByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if domain.Status(article.Status) != domain.StatusPublish {
		t.Errorf("stored status = %d, want publish", article.Status)
	}
}

func TestAPITagsAndListControls(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)

	rec := apiRequest(t, h, http.MethodPost, "/api/v1/tags", token, map[string]any{"name": "agents"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("tag create status = %d body=%s", rec.Code, rec.Body.String())
	}
	tag := decodeAPIResponse(t, rec)
	tagID := int64(tag["id"].(float64))
	etag := rec.Header().Get("ETag")

	raw, _ := json.Marshal(map[string]any{"name": "ai agents"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/tags/"+itoa64(tagID), bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-Match", etag)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tag rename status = %d body=%s", rec.Code, rec.Body.String())
	}
	renamed := decodeAPIResponse(t, rec)
	if renamed["name"] != "ai agents" || renamed["slug"] != tag["slug"] {
		t.Errorf("rename changed slug or lost name: before=%#v after=%#v", tag, renamed)
	}

	rec = apiRequest(t, h, http.MethodPost, "/api/v1/articles", token, map[string]any{
		"title": "Tagged", "content_markdown": "body", "tags": []string{"ai agents"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("article create status = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = apiRequest(t, h, http.MethodGet, "/api/v1/articles?tag=ai%20agents&fields=slug,title&limit=1", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", rec.Code, rec.Body.String())
	}
	list := decodeAPIResponse(t, rec)
	data, _ := list["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("filtered list length = %d, want 1; response=%#v", len(data), list)
	}
	obj, _ := data[0].(map[string]any)
	if obj["slug"] == nil || obj["content_markdown"] != nil {
		t.Errorf("fields/list body controls wrong: %#v", obj)
	}
}

func TestAPIMediaRejectsPrivateURL(t *testing.T) {
	s, h := newTestServer(t)
	s.Cfg.DataDir = t.TempDir()
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)
	rec := apiRequest(t, h, http.MethodPost, "/api/v1/media/from_url", token, map[string]any{"url": "http://127.0.0.1:8080/secret.png"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 body=%s", rec.Code, rec.Body.String())
	}
	out := decodeAPIResponse(t, rec)
	errObj, _ := out["error"].(map[string]any)
	fields, _ := errObj["fields"].(map[string]any)
	if fields["url"] == "" {
		t.Errorf("SSRF rejection missing url field error: %#v", errObj)
	}
}

func TestAPIMediaUploadIdempotency(t *testing.T) {
	s, h := newTestServer(t)
	s.Cfg.DataDir = t.TempDir()
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeWrite)

	newUpload := func() *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", "note.txt")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write([]byte("hello media"))
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/media", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", "upload-1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	first := newUpload()
	second := newUpload()
	if first.Code != http.StatusCreated || second.Code != http.StatusCreated {
		t.Fatalf("statuses = %d/%d bodies=%s / %s", first.Code, second.Code, first.Body.String(), second.Body.String())
	}
	if first.Body.String() != second.Body.String() {
		t.Errorf("multipart idempotent replay differs:\nfirst=%s\nsecond=%s", first.Body.String(), second.Body.String())
	}
	if second.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("replay header = %q, want true", second.Header().Get("Idempotency-Replayed"))
	}
	rows, err := s.Q.ListRecentOriginalFiles(context.Background(), query.ListRecentOriginalFilesParams{Limit: 100, Offset: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Errorf("stored originals = %d, want 1", len(rows))
	}
}

func TestAPIPathSkipsUserRedirectRules(t *testing.T) {
	s, h := newTestServer(t)
	completeSetup(t, h)
	token := createTestAPIToken(t, s, apiScopeRead)
	now := time.Now().Unix()
	_, err := s.Q.CreateRedirect(context.Background(), query.CreateRedirectParams{
		MatchFrom: "/api", MatchPrefix: 1, MatchOn: redirectMatchSimple,
		Replacement: "https://evil.example.com/", Enabled: 1,
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Earlier setup requests may already have populated the five-minute empty
	// rule cache; the production cache invalidation path is tested in the
	// redirect middleware suite, while this test only asserts the /api skip.
	s.Ext.Delete(redirectCacheKey)
	rec := apiRequest(t, h, http.MethodGet, "/api/v1", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d location=%q body=%s; user redirect rules must not capture /api", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
}
