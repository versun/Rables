package httpd

import (
	"database/sql"
	_ "embed"
	"errors"
	"net/http"
	"strings"

	"rables/internal/db/query"
	"rables/internal/domain"
	articlesvc "rables/internal/service/articles"

	"golang.org/x/net/html"
)

//go:embed api_openapi.json
var apiOpenAPIJSON string

//go:embed api_docs.md
var apiDocsMarkdown string

// apiIndex is the agent discovery document: one token plus this response is
// enough to find the machine-readable schema, human/LLM guide and collections.
func (s *Server) apiIndex(w http.ResponseWriter, r *http.Request) {
	tok, _ := currentAPIToken(r)
	st, err := s.Settings().Get(r.Context())
	if err != nil {
		s.apiInternalError(w, r, "api load settings", err)
		return
	}
	base := s.apiSiteBaseURL(r.Context(), r)
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"api_version": "v1",
		"site": map[string]any{
			"title":                apiString(st.Title),
			"description":          apiString(st.Description),
			"url":                  base,
			"time_zone":            st.TimeZone,
			"article_route_prefix": s.routePrefix(r.Context()),
		},
		"token": map[string]any{
			"name":       tok.Name,
			"scope":      tok.Scope,
			"expires_at": apiTimePtr(tok.ExpiresAt),
		},
		"links": map[string]string{
			"self":         "/api/v1",
			"openapi":      "/api/v1/openapi.json",
			"docs":         "/api/v1/docs.md",
			"articles":     "/api/v1/articles",
			"tags":         "/api/v1/tags",
			"media":        "/api/v1/media",
			"preview":      "/api/v1/preview",
			"jobs":         "/api/v1/jobs",
			"integrations": "/api/v1/integrations",
		},
		"conventions": map[string]any{
			"content_format":       "markdown_first",
			"write_default_status": "draft",
			"idempotency_header":   "Idempotency-Key",
			"dry_run_query":        "dry_run=true",
			"optimistic_locking":   "ETag + If-Match",
		},
	})
}

func (s *Server) apiMe(w http.ResponseWriter, r *http.Request) {
	tok, _ := currentAPIToken(r)
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"id":           tok.ID,
		"name":         tok.Name,
		"scope":        tok.Scope,
		"token_prefix": tok.TokenPrefix,
		"last_used_at": apiTimePtr(tok.LastUsedAt),
		"expires_at":   apiTimePtr(tok.ExpiresAt),
		"created_at":   apiTime(tok.CreatedAt),
	})
}

func (s *Server) apiOpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(apiOpenAPIJSON))
}

func (s *Server) apiDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(apiDocsMarkdown))
}

// apiIntegrations reports capability booleans only. Credentials are part of
// the permanently closed API surface, so this endpoint is safe for read tokens.
func (s *Server) apiIntegrations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Q.ListAllCrossposts(r.Context())
	if err != nil {
		s.apiInternalError(w, r, "api list integrations", err)
		return
	}
	crosspost := map[string]bool{}
	for _, platform := range articlesvc.CrosspostPlatforms {
		crosspost[platform] = false
	}
	for _, row := range rows {
		crosspost[row.Platform] = row.Enabled == 1
	}
	newsletter, err := articlesvc.NewsletterReady(r.Context(), s.Q)
	if err != nil {
		s.apiInternalError(w, r, "api newsletter integration", err)
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"crosspost":           crosspost,
		"newsletter":          newsletter,
		"credentials_exposed": false,
	})
}

type apiPreviewInput struct {
	ContentMarkdown string `json:"content_markdown"`
	ContentType     string `json:"content_type"`
	Description     string `json:"description"`
}

// apiPreview renders Markdown through exactly the same render/sanitize/lazy
// pipeline used when saving a Markdown article, then reports agent-actionable
// warnings instead of silently accepting risky markup.
func (s *Server) apiPreview(w http.ResponseWriter, r *http.Request) {
	var input apiPreviewInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	contentType := input.ContentType
	if contentType == "" {
		contentType = string(domain.ContentTypeMarkdown)
	}
	if contentType != string(domain.ContentTypeMarkdown) && contentType != string(domain.ContentTypeHTML) {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "content_type must be markdown or html", map[string]string{"content_type": "must be markdown or html"}, "Preview Markdown by default; raw HTML is sanitized before being returned.")
		return
	}
	if strings.TrimSpace(input.ContentMarkdown) == "" {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "content_markdown can't be blank", map[string]string{"content_markdown": "can't be blank"}, "Send {\"content_markdown\":\"# Hello\"}.")
		return
	}
	body := input.ContentMarkdown
	if contentType == string(domain.ContentTypeMarkdown) {
		body = domain.RenderMarkdown(body)
	}
	rendered := domain.AddLazyLoading(domain.SanitizeHTML(body))
	warnings := s.apiPreviewWarnings(r, rendered)
	if contentType == string(domain.ContentTypeHTML) && input.ContentMarkdown != rendered {
		warnings = append(warnings, "raw HTML was sanitized; inspect content_html before saving it")
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"content_html": rendered,
		"excerpt":      domain.BuildExcerpt(input.Description, rendered),
		"warnings":     warnings,
	})
}

func (s *Server) apiPreviewWarnings(r *http.Request, rendered string) []string {
	seen := map[string]bool{}
	warnings := []string{}
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			warnings = append(warnings, msg)
		}
	}
	nodes, err := html.ParseFragment(strings.NewReader(rendered), &html.Node{Type: html.ElementNode, Data: "body"})
	if err != nil {
		return []string{"rendered HTML could not be inspected for image warnings"}
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "img" {
			src := ""
			for _, attr := range n.Attr {
				if attr.Key == "src" {
					src = attr.Val
					break
				}
			}
			switch {
			case src == "":
				add("an image has an empty src")
			case strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://"):
				add("external image URL is not localized: upload it with POST /api/v1/media/from_url and use the returned markdown")
			case strings.HasPrefix(src, "/files/"):
				key := strings.TrimPrefix(src, "/files/")
				if i := strings.IndexAny(key, "?#"); i >= 0 {
					key = key[:i]
				}
				if _, err := s.Media().FileByKey(r.Context(), key); err != nil {
					add("local image path does not match an uploaded file: " + src)
				}
			case strings.HasPrefix(src, "data:"):
				add("embedded data-url image should be uploaded as media instead")
			default:
				add("relative image path may not resolve on the public article page: " + src)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	for _, n := range nodes {
		walk(n)
	}
	return warnings
}

// apiJobsList is the write-side job feed. It exists because the
// publish/schedule endpoints return job ids that agents need to poll; unlike
// the admin feed it only ever lists the article-centric kinds the API itself
// enqueues (the filter is in the SQL, so pagination cannot leak other kinds),
// and it requires the write scope.
func (s *Server) apiJobsList(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := apiLimitOffset(w, r)
	if !ok {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status == "all" {
		status = ""
	}
	switch status {
	case "", "queued", "running", "done", "failed":
	default:
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "unknown job status", map[string]string{"status": "use queued, running, done, failed or all"}, "Use status=queued or omit the filter.")
		return
	}
	total, err := s.Q.CountAPIJobRuns(r.Context(), status)
	if err != nil {
		s.apiInternalError(w, r, "api list jobs", err)
		return
	}
	rows, err := s.Q.ListAPIJobRuns(r.Context(), query.ListAPIJobRunsParams{Status: status, Limit: limit, Offset: offset})
	if err != nil {
		s.apiInternalError(w, r, "api list jobs", err)
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, job := range rows {
		data = append(data, apiJobMap(job))
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": apiNextCursor(offset, limit, total), "total": total})
}

func (s *Server) apiJobShow(w http.ResponseWriter, r *http.Request) {
	id, ok := apiIDParam(r, "id")
	if !ok {
		writeAPINotFound(w, r, "job")
		return
	}
	job, err := s.Q.GetJobRunByID(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeAPINotFound(w, r, "job")
		return
	}
	if err != nil {
		s.apiInternalError(w, r, "api get job", err)
		return
	}
	if !apiJobKinds[job.Kind] {
		// Kinds outside the API surface (imports, exports, notifications) are
		// indistinguishable from missing ids: the id space must not leak their
		// existence either.
		writeAPINotFound(w, r, "job")
		return
	}
	writeAPIJSON(w, http.StatusOK, apiJobMap(job))
}
