package httpd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"rables/internal/db/query"
	"rables/internal/domain"
	"rables/internal/jobs"
	articlesvc "rables/internal/service/articles"
	tagsvc "rables/internal/service/tags"
)

// apiArticleMetaInput is the nested metadata object accepted by article writes.
type apiArticleMetaInput struct {
	Title       *string `json:"title"`
	Description *string `json:"description"`
	Image       *string `json:"image"`
}

// apiArticleSourceInput is the nested source attribution object accepted by
// article writes.
type apiArticleSourceInput struct {
	Author  *string `json:"author"`
	URL     *string `json:"url"`
	Content *string `json:"content"`
}

// apiArticleWriteInput uses pointer fields so PATCH can distinguish an absent
// field (keep the stored value) from a present value. JSON null currently
// behaves like an absent field except for strings, where it decodes as nil;
// clear text fields by sending an empty string.
type apiArticleWriteInput struct {
	Title           *string                `json:"title"`
	Slug            *string                `json:"slug"`
	Status          *string                `json:"status"`
	ContentType     *string                `json:"content_type"`
	ContentMarkdown *string                `json:"content_markdown"`
	ContentHTML     *string                `json:"content_html"`
	Description     *string                `json:"description"`
	Tags            *[]string              `json:"tags"`
	Comment         *bool                  `json:"comment"`
	Meta            *apiArticleMetaInput   `json:"meta"`
	Source          *apiArticleSourceInput `json:"source"`
	ScheduledAt     *string                `json:"scheduled_at"`
	CreatedAt       *string                `json:"created_at"`
	SendNewsletter  *bool                  `json:"send_newsletter"`
	Crosspost       *[]string              `json:"crosspost"`
	SocialURLs      map[string]string      `json:"social_urls"`
}

// apiArticlesList implements GET /api/v1/articles with cursor pagination and
// the same search/tag/status filters as the admin list, plus updated_at since.
func (s *Server) apiArticlesList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	qv := r.URL.Query()

	statusFilter := int64(-1)
	if raw := strings.TrimSpace(qv.Get("status")); raw != "" {
		status, ok := articlesvc.ParseStatus(raw)
		if !ok {
			writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "unknown article status", map[string]string{"status": "must be draft, publish, schedule, trash or shared"}, "Use one of the documented status values.")
			return
		}
		statusFilter = int64(status)
	}
	untagged := int64(0)
	switch strings.ToLower(qv.Get("untagged")) {
	case "1", "true", "yes", "on":
		untagged = 1
	case "", "0", "false", "no", "off":
	default:
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "untagged must be a boolean", map[string]string{"untagged": "use true or false"}, "Use untagged=true to list articles with no tags.")
		return
	}
	tag := qv.Get("tag")
	if tag == untaggedTagParam {
		tag, untagged = "", 1
	}

	since := int64(0)
	if raw := strings.TrimSpace(qv.Get("since")); raw != "" {
		st, err := s.Settings().Get(ctx)
		if err != nil {
			s.apiInternalError(w, r, "load settings", err)
			return
		}
		t, err := parseAPITime(raw, st.TimeZone)
		if err != nil {
			writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "since is not a valid time", map[string]string{"since": "use RFC3339 or a site-local datetime"}, "Example: since=2026-12-04T15:00:00+08:00")
			return
		}
		since = t.Unix()
	}

	sortColumn, sortDir := qv.Get("sort"), "desc"
	switch sortColumn {
	case "", "created", "created_desc":
		sortColumn, sortDir = "created", "desc"
	case "created_asc":
		sortColumn, sortDir = "created", "asc"
	case "updated", "updated_desc":
		sortColumn, sortDir = "updated", "desc"
	case "updated_asc":
		sortColumn, sortDir = "updated", "asc"
	default:
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "unknown sort", map[string]string{"sort": "use created_asc, created_desc, updated_asc or updated_desc"}, "Use sort=created_desc (the default) or another documented value.")
		return
	}

	limit, offset, ok := apiLimitOffset(w, r)
	if !ok {
		return
	}
	searchLike := likeTerm(qv.Get("q"))
	countParams := query.CountAPIArticlesParams{
		StatusFilter: statusFilter,
		SearchLike:   searchLike,
		Tag:          tag,
		Untagged:     untagged,
		Since:        since,
	}
	total, err := s.Q.CountAPIArticles(ctx, countParams)
	if err != nil {
		s.apiInternalError(w, r, "api list articles: count", err)
		return
	}

	var rows []query.Article
	switch {
	case sortColumn == "updated" && sortDir == "asc":
		rows, err = s.Q.ListAPIArticlesUpdatedAsc(ctx, query.ListAPIArticlesUpdatedAscParams{
			StatusFilter: statusFilter, SearchLike: searchLike, Tag: tag, Untagged: untagged, Since: since,
			Offset: offset, Limit: limit,
		})
	case sortColumn == "updated":
		rows, err = s.Q.ListAPIArticlesUpdatedDesc(ctx, query.ListAPIArticlesUpdatedDescParams{
			StatusFilter: statusFilter, SearchLike: searchLike, Tag: tag, Untagged: untagged, Since: since,
			Offset: offset, Limit: limit,
		})
	case sortDir == "asc":
		rows, err = s.Q.ListAPIArticlesCreatedAsc(ctx, query.ListAPIArticlesCreatedAscParams{
			StatusFilter: statusFilter, SearchLike: searchLike, Tag: tag, Untagged: untagged, Since: since,
			Offset: offset, Limit: limit,
		})
	default:
		rows, err = s.Q.ListAPIArticlesCreatedDesc(ctx, query.ListAPIArticlesCreatedDescParams{
			StatusFilter: statusFilter, SearchLike: searchLike, Tag: tag, Untagged: untagged, Since: since,
			Offset: offset, Limit: limit,
		})
	}
	if err != nil {
		s.apiInternalError(w, r, "api list articles", err)
		return
	}

	tagsByArticle := make(map[int64][]string, len(rows))
	postsByArticle := make(map[int64][]query.SocialMediaPost, len(rows))
	if len(rows) > 0 {
		ids := make([]int64, len(rows))
		for i, article := range rows {
			ids[i] = article.ID
		}
		tagRows, err := s.Q.ListArticleTagNames(ctx, ids)
		if err != nil {
			s.apiInternalError(w, r, "api list articles: tags", err)
			return
		}
		for _, row := range tagRows {
			tagsByArticle[row.ArticleID] = append(tagsByArticle[row.ArticleID], row.Name)
		}
		postRows, err := s.Q.ListSocialPostsForArticles(ctx, ids)
		if err != nil {
			s.apiInternalError(w, r, "api list articles: social posts", err)
			return
		}
		for _, post := range postRows {
			postsByArticle[post.ArticleID] = append(postsByArticle[post.ArticleID], post)
		}
	}

	fields := qv.Get("fields")
	data := make([]map[string]any, 0, len(rows))
	for _, article := range rows {
		tags := tagsByArticle[article.ID]
		if tags == nil {
			tags = []string{}
		}
		obj, err := s.apiArticleObject(ctx, r, article, tags, postsByArticle[article.ID], false, nil)
		if err != nil {
			s.apiInternalError(w, r, "api list articles: associations", err)
			return
		}
		data = append(data, filterAPIFields(obj, fields))
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"data":        data,
		"next_cursor": apiNextCursor(offset, limit, total),
		"total":       total,
	})
}

func (s *Server) apiArticleShow(w http.ResponseWriter, r *http.Request) {
	id, ok := apiIDParam(r, "id")
	if !ok {
		writeAPINotFound(w, r, "article")
		return
	}
	article, err := s.Q.GetAdminArticleByID(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeAPINotFound(w, r, "article")
		return
	}
	if err != nil {
		s.apiInternalError(w, r, "api get article", err)
		return
	}
	s.writeAPIArticle(w, r, article)
}

func (s *Server) apiArticleBySlug(w http.ResponseWriter, r *http.Request) {
	article, err := s.Q.GetAdminArticleBySlug(r.Context(), nullSlug(slugParam(r, "slug")))
	if errors.Is(err, sql.ErrNoRows) {
		writeAPINotFound(w, r, "article")
		return
	}
	if err != nil {
		s.apiInternalError(w, r, "api get article by slug", err)
		return
	}
	s.writeAPIArticle(w, r, article)
}

func (s *Server) writeAPIArticle(w http.ResponseWriter, r *http.Request, article query.Article) {
	s.writeAPIArticleWithIncludes(w, r, article, parseAPIIncludes(r.URL.Query().Get("include")))
}

func (s *Server) writeAPIArticleWithIncludes(w http.ResponseWriter, r *http.Request, article query.Article, includes map[string]bool) {
	obj, err := s.apiArticleMap(r.Context(), r, article, true, includes)
	if err != nil {
		s.apiInternalError(w, r, "api render article", err)
		return
	}
	setAPIETag(w, article.LockVersion)
	writeAPIJSON(w, http.StatusOK, obj)
}

// apiArticleMap converts the database row to the public object. includeBody
// controls content_markdown (single-resource default); content_html is opt-in
// through include=html because list responses are meant to stay small.
func (s *Server) apiArticleMap(ctx context.Context, r *http.Request, article query.Article, includeBody bool, includes map[string]bool) (map[string]any, error) {
	tagRows, err := s.Q.ListArticleTagNames(ctx, []int64{article.ID})
	if err != nil {
		return nil, err
	}
	tags := make([]string, 0, len(tagRows))
	for _, row := range tagRows {
		tags = append(tags, row.Name)
	}
	postRows, err := s.Q.ListSocialPostsByArticleID(ctx, article.ID)
	if err != nil {
		return nil, err
	}
	return s.apiArticleObject(ctx, r, article, tags, postRows, includeBody, includes)
}

func (s *Server) apiArticleObject(ctx context.Context, r *http.Request, article query.Article, tags []string, postRows []query.SocialMediaPost, includeBody bool, includes map[string]bool) (map[string]any, error) {
	if includes == nil {
		includes = map[string]bool{}
	}
	socialURLs := map[string]string{}
	crossposts := make([]map[string]string, 0, len(postRows))
	for _, post := range postRows {
		socialURLs[post.Platform] = post.Url
		if post.Url != "" {
			crossposts = append(crossposts, map[string]string{"platform": post.Platform, "url": post.Url})
		}
	}

	obj := map[string]any{
		"id":           article.ID,
		"slug":         article.Slug.String,
		"title":        article.Title.String,
		"status":       domain.Status(article.Status).String(),
		"content_type": article.ContentType,
		"description":  article.Description.String,
		"excerpt":      article.Excerpt.String,
		"tags":         tags,
		"comment":      article.Comment == 1,
		"meta": map[string]string{
			"title":       article.MetaTitle.String,
			"description": article.MetaDescription.String,
			"image":       article.MetaImage.String,
		},
		"source": map[string]string{
			"author":  article.SourceAuthor.String,
			"url":     article.SourceUrl.String,
			"content": article.SourceContent.String,
		},
		"scheduled_at": apiTimePtr(article.ScheduledAt),
		"created_at":   apiTime(article.CreatedAt),
		"updated_at":   apiTime(article.UpdatedAt),
		"url":          s.apiArticleURL(ctx, r, article.Slug.String),
		"social_urls":  socialURLs,
	}
	if includeBody {
		obj["content_markdown"] = article.ContentMarkdown.String
	}
	if includes["html"] {
		obj["content_html"] = article.ContentHtml.String
	}
	if includes["crossposts"] {
		obj["crossposts"] = crossposts
	}
	if includes["comments"] {
		rows, err := s.Q.ListCommentsForCommentable(ctx, query.ListCommentsForCommentableParams{
			CommentableType: sql.NullString{String: "Article", Valid: true},
			CommentableID:   sql.NullInt64{Int64: article.ID, Valid: true},
		})
		if err != nil {
			return nil, err
		}
		commentsOut := make([]map[string]any, 0, len(rows))
		for _, c := range rows {
			var parentID any
			if c.ParentID.Valid {
				parentID = c.ParentID.Int64
			}
			commentsOut = append(commentsOut, map[string]any{
				"id":           c.ID,
				"parent_id":    parentID,
				"author_name":  c.AuthorName,
				"author_url":   apiString(c.AuthorUrl),
				"author_email": apiString(c.AuthorEmail),
				"content":      c.Content,
				"status":       domain.CommentStatus(c.Status).String(),
				"platform":     apiString(c.Platform),
				"url":          apiString(c.Url),
				"published_at": apiTimePtr(c.PublishedAt),
				"created_at":   apiTime(c.CreatedAt),
			})
		}
		obj["comments"] = commentsOut
	}
	return obj, nil
}

func (s *Server) apiExecuteArticleSave(w http.ResponseWriter, r *http.Request, existing *query.Article, input *apiArticleWriteInput, ifMatchVersion *int64, action, validationHint string) {
	params, fieldErrors, err := s.apiArticleParams(r.Context(), input, existing)
	if err != nil {
		s.apiInternalError(w, r, "api prepare article params", err)
		return
	}
	if len(fieldErrors) > 0 {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "article validation failed", fieldErrors, validationHint)
		return
	}
	if !s.apiDistributionAllowed(w, r, params) {
		return
	}
	params.IfMatchVersion = ifMatchVersion
	if apiDryRun(r) {
		s.apiDryRunArticleSave(w, r, existing, params, action)
		return
	}
	s.apiSaveArticleAndRespond(w, r, existing, params)
}

func (s *Server) apiArticleCreate(w http.ResponseWriter, r *http.Request) {
	var input apiArticleWriteInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	s.apiExecuteArticleSave(w, r, nil, &input, nil, "create", "Fix the fields and retry. New API articles default to status=draft unless status is provided.")
}

func (s *Server) apiArticleUpdate(w http.ResponseWriter, r *http.Request) {
	article, ok := s.apiArticleForWrite(w, r)
	if !ok {
		return
	}
	ifMatchVersion, ok := apiIfMatchVersion(w, r)
	if !ok {
		return
	}
	var input apiArticleWriteInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	s.apiExecuteArticleSave(w, r, &article, &input, ifMatchVersion, "update", "PATCH only changes fields that are present; GET the article to inspect current values.")
}

func (s *Server) apiArticleUpsertBySlug(w http.ResponseWriter, r *http.Request) {
	slug := slugParam(r, "slug")
	if domain.IsBlank(slug) || !domain.IsValidSlug(slug) {
		// The save pipeline strips URL-unsafe characters and replaces blank
		// slugs. Letting a dirty or blank slug through would create the
		// article under a DIFFERENT slug than the path asked for, breaking
		// idempotent repeat syncs. Rejecting keeps the path/response slug
		// contract exact.
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed",
			"slug is blank or contains characters the API normalizes away",
			map[string]string{"slug": "must be non-blank and must not contain any of ./?#%\\ or control characters"},
			fmt.Sprintf("Use the normalized form %q (or pick another slug) consistently as the sync key.", domain.CleanSlug(slug)))
		return
	}
	existing, err := s.Q.GetAdminArticleBySlug(r.Context(), nullSlug(slug))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.apiInternalError(w, r, "api upsert lookup", err)
		return
	}
	var existingPtr *query.Article
	var ifMatchVersion *int64
	action := "create"
	if errors.Is(err, sql.ErrNoRows) {
		if strings.TrimSpace(r.Header.Get("If-Match")) != "" {
			writeAPIConflict(w, r)
			return
		}
	} else {
		if existing.ContentType == string(domain.ContentTypeHTMLArchive) {
			writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "html_archive articles cannot be written through the JSON API", map[string]string{"content_type": "html_archive is not supported"}, "Edit archive-backed articles in the admin UI.")
			return
		}
		v, ok := apiIfMatchVersion(w, r)
		if !ok {
			return
		}
		existingPtr = &existing
		ifMatchVersion = v
		action = "update"
	}
	var input apiArticleWriteInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	// The path is authoritative for upserts; this is what makes syncing a
	// directory of Markdown files safe even when the body omits slug.
	input.Slug = &slug
	s.apiExecuteArticleSave(w, r, existingPtr, &input, ifMatchVersion, action, "Fix the fields and retry the upsert.")
}

func (s *Server) apiArticleForWrite(w http.ResponseWriter, r *http.Request) (query.Article, bool) {
	id, ok := apiIDParam(r, "id")
	if !ok {
		writeAPINotFound(w, r, "article")
		return query.Article{}, false
	}
	article, err := s.Q.GetAdminArticleByID(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeAPINotFound(w, r, "article")
		return query.Article{}, false
	}
	if err != nil {
		s.apiInternalError(w, r, "api get article", err)
		return query.Article{}, false
	}
	if article.ContentType == string(domain.ContentTypeHTMLArchive) {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "html_archive articles cannot be written through the JSON API", map[string]string{"content_type": "html_archive is not supported"}, "Edit archive-backed articles in the admin UI.")
		return query.Article{}, false
	}
	return article, true
}

// apiArticleParams overlays input onto the stored record (or create defaults)
// and returns field-level validation errors before any write is attempted.
func (s *Server) apiArticleParams(ctx context.Context, input *apiArticleWriteInput, existing *query.Article) (articlesvc.SaveParams, map[string]string, error) {
	fieldErrors := map[string]string{}
	st, err := s.Settings().Get(ctx)
	tzName := "UTC"
	if err == nil {
		tzName = st.TimeZone
	}

	params := articlesvc.SaveParams{
		ContentType: string(domain.ContentTypeMarkdown),
		Status:      domain.StatusDraft,
		Comment:     true,
		Crosspost:   map[string]bool{},
		SocialURLs:  map[string]string{},
		Now:         time.Now().UTC(),
	}
	if existing != nil {
		params.Title = existing.Title.String
		params.Slug = existing.Slug.String
		params.ContentType = existing.ContentType
		if params.ContentType == string(domain.ContentTypeRichText) {
			// Like the admin edit form, opening a legacy rich-text record through a
			// modern editor converts it losslessly to the already-rendered HTML.
			params.ContentType = string(domain.ContentTypeHTML)
		}
		if params.ContentType == string(domain.ContentTypeMarkdown) {
			params.ContentHTML = existing.ContentMarkdown.String
		} else {
			params.ContentHTML = existing.ContentHtml.String
		}
		params.Description = existing.Description.String
		params.MetaTitle = existing.MetaTitle.String
		params.MetaImage = existing.MetaImage.String
		params.MetaDescription = existing.MetaDescription.String
		params.SourceAuthor = existing.SourceAuthor.String
		params.SourceURL = existing.SourceUrl.String
		params.SourceContent = existing.SourceContent.String
		params.Status = domain.Status(existing.Status)
		params.Comment = existing.Comment == 1
		params.SendNewsletter = existing.ScheduledSendNewsletter == 1
		for _, platform := range articlesvc.ParseScheduledPlatforms(existing.ScheduledCrosspostPlatforms) {
			params.Crosspost[platform] = true
		}
		if existing.ScheduledAt.Valid {
			t := time.Unix(existing.ScheduledAt.Int64, 0).UTC()
			params.ScheduledAt = &t
		}
		if input.Tags == nil {
			rows, err := s.Q.ListArticleTagNames(ctx, []int64{existing.ID})
			if err != nil {
				return articlesvc.SaveParams{}, nil, err
			}
			names := make([]string, 0, len(rows))
			for _, row := range rows {
				names = append(names, row.Name)
			}
			params.TagList = strings.Join(names, ",")
		}
	}

	if input.Title != nil {
		params.Title = *input.Title
	}
	if input.Slug != nil {
		params.Slug = *input.Slug
	}
	if input.Description != nil {
		params.Description = *input.Description
	}
	if input.Tags != nil {
		params.TagList = strings.Join(*input.Tags, ",")
	}
	if input.Comment != nil {
		params.Comment = *input.Comment
	}
	if input.Meta != nil {
		if input.Meta.Title != nil {
			params.MetaTitle = *input.Meta.Title
		}
		if input.Meta.Description != nil {
			params.MetaDescription = *input.Meta.Description
		}
		if input.Meta.Image != nil {
			params.MetaImage = *input.Meta.Image
		}
	}
	if input.Source != nil {
		if input.Source.Author != nil {
			params.SourceAuthor = *input.Source.Author
		}
		if input.Source.URL != nil {
			params.SourceURL = *input.Source.URL
		}
		if input.Source.Content != nil {
			params.SourceContent = *input.Source.Content
		}
	}
	if input.Status != nil {
		status, ok := articlesvc.ParseStatus(*input.Status)
		if !ok {
			fieldErrors["status"] = "must be draft, publish, schedule, trash or shared"
		} else {
			params.Status = status
		}
	}

	if input.ContentMarkdown != nil && input.ContentHTML != nil {
		fieldErrors["content_markdown"] = "send either content_markdown or content_html, not both"
		fieldErrors["content_html"] = "send either content_markdown or content_html, not both"
	}
	prevContentType := params.ContentType
	explicitType := input.ContentType != nil
	if explicitType {
		switch *input.ContentType {
		case string(domain.ContentTypeMarkdown), string(domain.ContentTypeHTML):
			params.ContentType = *input.ContentType
		default:
			fieldErrors["content_type"] = "must be markdown or html (html_archive and rich_text are not writable through the API)"
		}
	}
	if existing != nil && explicitType && params.ContentType != prevContentType && input.ContentMarkdown == nil && input.ContentHTML == nil {
		if params.ContentType == string(domain.ContentTypeMarkdown) {
			fieldErrors["content_markdown"] = "content_markdown is required when switching content_type to markdown"
		} else {
			fieldErrors["content_html"] = "content_html is required when switching content_type to html"
		}
	}
	if input.ContentMarkdown != nil {
		if explicitType && params.ContentType != string(domain.ContentTypeMarkdown) {
			fieldErrors["content_markdown"] = "content_markdown requires content_type=markdown"
		} else {
			if !explicitType {
				params.ContentType = string(domain.ContentTypeMarkdown)
			}
			params.ContentHTML = *input.ContentMarkdown
		}
	}
	if input.ContentHTML != nil {
		if explicitType && params.ContentType != string(domain.ContentTypeHTML) {
			fieldErrors["content_html"] = "content_html requires content_type=html"
		} else {
			if !explicitType {
				params.ContentType = string(domain.ContentTypeHTML)
			}
			params.ContentHTML = *input.ContentHTML
		}
	}

	if input.Crosspost != nil {
		params.Crosspost = map[string]bool{}
		for _, platform := range *input.Crosspost {
			if !isCrosspostPlatform(platform) {
				fieldErrors["crosspost"] = "unknown platform " + platform
				continue
			}
			params.Crosspost[platform] = true
		}
	}
	if input.SendNewsletter != nil {
		params.SendNewsletter = *input.SendNewsletter
	}
	if input.SocialURLs != nil {
		params.SocialURLs = map[string]string{}
		for platform, value := range input.SocialURLs {
			if !isCrosspostPlatform(platform) {
				fieldErrors["social_urls"] = "unknown platform " + platform
				continue
			}
			params.SocialURLs[platform] = value
		}
	}
	if input.CreatedAt != nil {
		if t, err := parseAPITime(*input.CreatedAt, tzName); err != nil {
			fieldErrors["created_at"] = "use RFC3339 or a site-local datetime"
		} else {
			params.CreatedAt = t
		}
	}
	if input.ScheduledAt != nil {
		if strings.TrimSpace(*input.ScheduledAt) == "" {
			params.ScheduledAt = nil
		} else if t, err := parseAPITime(*input.ScheduledAt, tzName); err != nil {
			fieldErrors["scheduled_at"] = "use RFC3339 or a site-local datetime"
		} else {
			params.ScheduledAt = &t
		}
	}

	if existing == nil && input.Status == nil {
		// The confirmed API safety default: agent-created articles are drafts
		// unless the caller explicitly asks for another status.
		params.Status = domain.StatusDraft
	}
	return params, fieldErrors, nil
}

func apiParamsHaveDistribution(p articlesvc.SaveParams) bool {
	if p.Status != domain.StatusPublish && p.Status != domain.StatusSchedule {
		return false
	}
	return p.SendNewsletter || len(articlesvc.SelectedPlatforms(p.Crosspost)) > 0
}

func (s *Server) apiDistributionAllowed(w http.ResponseWriter, r *http.Request, p articlesvc.SaveParams) bool {
	if apiParamsHaveDistribution(p) && !apiTokenHasScope(r, apiScopeFull) {
		writeAPIScopeError(w, r, apiScopeFull)
		return false
	}
	return true
}

func (s *Server) writeAPIArticleWriteError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeAPINotFound(w, r, "article")
	case errors.Is(err, domain.ErrLockConflict):
		writeAPIConflict(w, r)
	default:
		s.apiInternalError(w, r, operation, err)
	}
}

func (s *Server) apiSaveArticleAndRespond(w http.ResponseWriter, r *http.Request, existing *query.Article, params articlesvc.SaveParams) {
	ctx := r.Context()
	highWater, err := s.apiJobHighWater(ctx)
	if err != nil {
		s.apiInternalError(w, r, "api article jobs high-water mark", err)
		return
	}
	article, validationErrs, err := articlesvc.Save(ctx, s.DB, existing, params)
	if err != nil {
		s.writeAPIArticleWriteError(w, r, "api save article", err)
		return
	}
	if len(validationErrs) > 0 {
		writeAPIArticleValidationError(w, r, validationErrs)
		return
	}
	obj, err := s.apiArticleMap(ctx, r, article, true, parseAPIIncludes(r.URL.Query().Get("include")))
	if err != nil {
		s.apiInternalError(w, r, "api render saved article", err)
		return
	}
	jobsOut, err := s.apiJobsForArticleAfter(ctx, highWater, article.ID)
	if err != nil {
		s.apiInternalError(w, r, "api list article jobs", err)
		return
	}
	if len(jobsOut) > 0 {
		obj["jobs"] = jobsOut
	}
	setAPIETag(w, article.LockVersion)
	status := http.StatusOK
	if existing == nil {
		status = http.StatusCreated
	}
	if len(jobsOut) > 0 {
		status = http.StatusAccepted
	}
	writeAPIJSON(w, status, obj)
}

func (s *Server) apiDryRunArticleSave(w http.ResponseWriter, r *http.Request, existing *query.Article, params articlesvc.SaveParams, action string) {
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		s.apiInternalError(w, r, "api dry-run begin", err)
		return
	}
	article, validationErrs, saveErr := articlesvc.SaveInTx(r.Context(), tx, existing, params)
	_ = tx.Rollback()
	if saveErr != nil {
		s.writeAPIArticleWriteError(w, r, "api dry-run save", saveErr)
		return
	}
	if len(validationErrs) > 0 {
		writeAPIArticleValidationError(w, r, validationErrs)
		return
	}
	existingID := int64(0)
	if existing != nil {
		existingID = existing.ID
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"would": map[string]any{
			"action":  action,
			"status":  domain.Status(article.Status).String(),
			"slug":    article.Slug.String,
			"url":     s.apiArticleURL(r.Context(), r, article.Slug.String),
			"effects": s.apiPlannedEffects(r.Context(), params.Status, params.Crosspost, params.SendNewsletter, existingID),
		},
		"warnings": apiArticleWarnings(params),
	})
}

func apiArticleWarnings(p articlesvc.SaveParams) []string {
	var warnings []string
	if strings.TrimSpace(p.MetaDescription) == "" {
		warnings = append(warnings, "meta_description is empty")
	}
	if strings.TrimSpace(p.Title) == "" {
		warnings = append(warnings, "title is empty; the public page will fall back to extracted text or the slug")
	}
	if p.Status == domain.StatusPublish && len(articlesvc.SelectedPlatforms(p.Crosspost)) == 0 && !p.SendNewsletter {
		warnings = append(warnings, "publishing has no crosspost or newsletter distribution selected")
	}
	return warnings
}

func (s *Server) apiPlannedEffects(ctx context.Context, status domain.Status, crosspost map[string]bool, sendNewsletter bool, articleID int64) []string {
	var effects []string
	if status == domain.StatusSchedule {
		effects = append(effects, "publish_article")
	}
	if status != domain.StatusPublish && status != domain.StatusSchedule {
		return effects
	}
	alreadyPosted := map[string]bool{}
	if articleID > 0 {
		if posts, err := s.Q.ListFetchableSocialPosts(ctx, articleID); err == nil {
			for _, post := range posts {
				alreadyPosted[post.Platform] = true
			}
		}
	}
	for _, platform := range articlesvc.SelectedPlatforms(crosspost) {
		if platform == "xiaohongshu" || alreadyPosted[platform] {
			continue
		}
		enabled, err := articlesvc.CrosspostEnabled(ctx, s.Q, platform)
		if err == nil && enabled {
			effects = append(effects, "crosspost:"+platform)
		}
	}
	if sendNewsletter {
		if ready, err := articlesvc.NewsletterReady(ctx, s.Q); err == nil && ready {
			effects = append(effects, "newsletter")
		}
	}
	return effects
}

func writeAPIArticleValidationError(w http.ResponseWriter, r *http.Request, validationErrs []string) {
	fields := map[string]string{}
	code := "validation_failed"
	for _, msg := range validationErrs {
		lower := strings.ToLower(msg)
		switch {
		case strings.Contains(lower, "slug"):
			fields["slug"] = msg
			if strings.Contains(lower, "taken") {
				code = "slug_taken"
			}
		case strings.Contains(lower, "scheduled at"):
			fields["scheduled_at"] = msg
		case strings.Contains(lower, "content"), strings.Contains(lower, "html content"):
			fields["content_markdown"] = msg
		case strings.Contains(lower, "archive"):
			fields["content_type"] = msg
		default:
			fields["base"] = msg
		}
	}
	hint := "Fix the fields and retry."
	if code == "slug_taken" {
		hint = "Choose another slug, or update the existing article with PATCH /api/v1/articles/{id} or PUT /api/v1/articles/by-slug/{slug}."
	}
	writeAPIError(w, r, http.StatusUnprocessableEntity, code, strings.Join(validationErrs, "; "), fields, hint)
}

func (s *Server) apiArticleDelete(w http.ResponseWriter, r *http.Request) {
	article, ok := s.apiArticleForWrite(w, r)
	if !ok {
		return
	}
	ifMatchVersion, ok := apiIfMatchVersion(w, r)
	if !ok {
		return
	}
	permanent := strings.EqualFold(r.URL.Query().Get("permanent"), "true") || r.URL.Query().Get("permanent") == "1"
	if permanent {
		if !apiTokenHasScope(r, apiScopeFull) {
			writeAPIScopeError(w, r, apiScopeFull)
			return
		}
		if got := r.URL.Query().Get("confirm"); got != article.Slug.String {
			writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "permanent deletion requires confirm equal to the article slug", map[string]string{"confirm": "must equal the article slug"}, "Retry with permanent=true&confirm="+article.Slug.String+".")
			return
		}
		if apiDryRun(r) {
			if !checkAPIDryRunVersion(w, r, ifMatchVersion, article.LockVersion) {
				return
			}
			writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "delete_permanently", "id": article.ID, "slug": article.Slug.String}, "warnings": []string{"permanent deletion cannot be undone"}})
			return
		}
		if err := articlesvc.Destroy(r.Context(), s.DB, article.ID, s.Cfg.DataDir, ifMatchVersion); err != nil {
			s.writeAPIArticleWriteError(w, r, "api destroy article", err)
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": article.ID, "slug": article.Slug.String})
		return
	}

	if apiDryRun(r) {
		if !checkAPIDryRunVersion(w, r, ifMatchVersion, article.LockVersion) {
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "trash", "id": article.ID, "slug": article.Slug.String}, "warnings": []string{"the article will no longer be publicly visible"}})
		return
	}
	updated, err := articlesvc.TransitionStatusWithEffects(r.Context(), s.DB, article.ID, domain.StatusTrash, time.Now(), articlesvc.TransitionEffects{IfMatchVersion: ifMatchVersion})
	if err != nil {
		s.writeAPIArticleWriteError(w, r, "api trash article", err)
		return
	}
	s.writeAPIArticleWithIncludes(w, r, updated, nil)
}

type apiPublishInput struct {
	Crosspost      *[]string `json:"crosspost"`
	SendNewsletter *bool     `json:"send_newsletter"`
}

func (s *Server) apiArticlePublish(w http.ResponseWriter, r *http.Request) {
	article, ok := s.apiArticleForWrite(w, r)
	if !ok {
		return
	}
	var input apiPublishInput
	if !decodeAPIJSON(w, r, &input, true) {
		return
	}
	override := input.Crosspost != nil || input.SendNewsletter != nil
	crosspost := map[string]bool{}
	fieldErrors := map[string]string{}
	if input.Crosspost != nil {
		for _, platform := range *input.Crosspost {
			if !isCrosspostPlatform(platform) {
				fieldErrors["crosspost"] = "unknown platform " + platform
			} else {
				crosspost[platform] = true
			}
		}
	}
	sendNewsletter := input.SendNewsletter != nil && *input.SendNewsletter
	if !override && domain.Status(article.Status) == domain.StatusSchedule {
		for _, platform := range articlesvc.ParseScheduledPlatforms(article.ScheduledCrosspostPlatforms) {
			crosspost[platform] = true
		}
		sendNewsletter = article.ScheduledSendNewsletter == 1
	}
	if len(fieldErrors) > 0 {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "publish validation failed", fieldErrors, "Use crosspost as an array of mastodon, twitter, bluesky or xiaohongshu.")
		return
	}
	if (sendNewsletter || len(articlesvc.SelectedPlatforms(crosspost)) > 0) && !apiTokenHasScope(r, apiScopeFull) {
		writeAPIScopeError(w, r, apiScopeFull)
		return
	}
	ifMatchVersion, ok := apiIfMatchVersion(w, r)
	if !ok {
		return
	}
	if apiDryRun(r) {
		if !checkAPIDryRunVersion(w, r, ifMatchVersion, article.LockVersion) {
			return
		}
		effects := s.apiPlannedEffects(r.Context(), domain.StatusPublish, crosspost, sendNewsletter, article.ID)
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "publish", "id": article.ID, "status": "publish", "effects": effects}, "warnings": []string{"published articles are publicly visible; crosspost and newsletter effects cannot be recalled"}})
		return
	}

	highWater, err := s.apiJobHighWater(r.Context())
	if err != nil {
		s.apiInternalError(w, r, "api publish high-water mark", err)
		return
	}
	updated, err := articlesvc.TransitionStatusWithEffects(r.Context(), s.DB, article.ID, domain.StatusPublish, time.Now(), articlesvc.TransitionEffects{
		Crosspost:      crosspost,
		SendNewsletter: sendNewsletter,
		Override:       override,
		IfMatchVersion: ifMatchVersion,
	})
	if err != nil {
		s.writeAPIArticleWriteError(w, r, "api publish article", err)
		return
	}
	s.writeAPIActionArticle(w, r, updated, highWater)
}

func (s *Server) apiArticleUnpublish(w http.ResponseWriter, r *http.Request) {
	article, ok := s.apiArticleForWrite(w, r)
	if !ok {
		return
	}
	ifMatchVersion, ok := apiIfMatchVersion(w, r)
	if !ok {
		return
	}
	if apiDryRun(r) {
		if !checkAPIDryRunVersion(w, r, ifMatchVersion, article.LockVersion) {
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "unpublish", "id": article.ID, "status": "draft"}, "warnings": []string{"the article will no longer be publicly visible; already-sent crossposts or newsletters cannot be recalled"}})
		return
	}
	updated, err := articlesvc.TransitionStatusWithEffects(r.Context(), s.DB, article.ID, domain.StatusDraft, time.Now(), articlesvc.TransitionEffects{IfMatchVersion: ifMatchVersion})
	if err != nil {
		s.writeAPIArticleWriteError(w, r, "api unpublish article", err)
		return
	}
	s.writeAPIArticleWithIncludes(w, r, updated, nil)
}

type apiScheduleInput struct {
	ScheduledAt    *string   `json:"scheduled_at"`
	Crosspost      *[]string `json:"crosspost"`
	SendNewsletter *bool     `json:"send_newsletter"`
}

func (s *Server) apiArticleSchedule(w http.ResponseWriter, r *http.Request) {
	article, ok := s.apiArticleForWrite(w, r)
	if !ok {
		return
	}
	var input apiScheduleInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	if input.ScheduledAt == nil || strings.TrimSpace(*input.ScheduledAt) == "" {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "scheduled_at is required", map[string]string{"scheduled_at": "can't be blank"}, "Send scheduled_at as RFC3339, for example 2026-12-05T09:00:00+08:00.")
		return
	}
	ifMatchVersion, ok := apiIfMatchVersion(w, r)
	if !ok {
		return
	}
	status := "schedule"
	writeInput := apiArticleWriteInput{
		Status:         &status,
		ScheduledAt:    input.ScheduledAt,
		Crosspost:      input.Crosspost,
		SendNewsletter: input.SendNewsletter,
	}
	s.apiExecuteArticleSave(w, r, &article, &writeInput, ifMatchVersion, "schedule", "Use crosspost as an array of known platforms and scheduled_at as RFC3339.")
}

type apiCrosspostInput struct {
	Platforms []string `json:"platforms"`
}

func (s *Server) apiArticleCrosspost(w http.ResponseWriter, r *http.Request) {
	article, ok := s.apiArticleForWrite(w, r)
	if !ok {
		return
	}
	var input apiCrosspostInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	if len(input.Platforms) == 0 {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "platforms is required", map[string]string{"platforms": "select at least one platform"}, "Send platforms as an array such as [\"mastodon\"].")
		return
	}
	if article.Status != int64(domain.StatusPublish) {
		writeAPIError(w, r, http.StatusConflict, "conflict", "only published articles can be crossposted", nil, "Publish the article first, then retry crosspost.")
		return
	}
	now := time.Now().UTC()
	var enabled []string
	seen := map[string]bool{}
	skipped := map[string]string{}
	for _, platform := range input.Platforms {
		if seen[platform] {
			continue
		}
		seen[platform] = true
		if !isCrosspostPlatform(platform) {
			skipped[platform] = "unknown platform"
			continue
		}
		if platform == "xiaohongshu" {
			skipped[platform] = "platform does not support automated crossposting"
			continue
		}
		isEnabled, err := articlesvc.CrosspostEnabled(r.Context(), s.Q, platform)
		if err != nil {
			s.apiInternalError(w, r, "api crosspost platform lookup", err)
			return
		}
		if !isEnabled {
			skipped[platform] = "platform is not enabled"
			continue
		}
		enabled = append(enabled, platform)
	}
	if len(enabled) == 0 {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "no requested platform can be crossposted to", map[string]string{"platforms": "all requested platforms are unknown or disabled"}, "Check GET /api/v1/integrations and enable a platform in the admin UI.")
		return
	}
	if apiDryRun(r) {
		effects := []string{}
		for _, platform := range enabled {
			effects = append(effects, "crosspost:"+platform)
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "crosspost", "id": article.ID, "effects": effects, "skipped": skipped}, "warnings": []string{"crossposts cannot be recalled once the worker sends them"}})
		return
	}
	jobsOut := make([]map[string]any, 0, len(enabled))
	for _, platform := range enabled {
		jobObj, err := s.apiEnqueueJob(r.Context(), jobs.KindCrosspost, articlesvc.CrosspostPayload{ArticleID: article.ID, Platform: platform, RequestedAt: now.Unix()}, now)
		if err != nil {
			s.apiInternalError(w, r, "api enqueue crosspost", err)
			return
		}
		if jobObj != nil {
			jobsOut = append(jobsOut, jobObj)
		}
	}
	writeAPIJSON(w, http.StatusAccepted, map[string]any{"article_id": article.ID, "jobs": jobsOut, "skipped": skipped})
}

func (s *Server) apiArticleNewsletter(w http.ResponseWriter, r *http.Request) {
	article, ok := s.apiArticleForWrite(w, r)
	if !ok {
		return
	}
	if article.Status != int64(domain.StatusPublish) {
		writeAPIError(w, r, http.StatusConflict, "conflict", "only published articles can be sent as newsletters", nil, "Publish the article first, then retry newsletter.")
		return
	}
	ready, err := articlesvc.NewsletterReady(r.Context(), s.Q)
	if err != nil {
		s.apiInternalError(w, r, "api newsletter settings", err)
		return
	}
	if !ready {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "newsletter is not enabled and configured", nil, "Configure newsletter delivery in the admin UI; credentials are intentionally not available through the API.")
		return
	}
	if apiDryRun(r) {
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "newsletter", "id": article.ID, "effects": []string{"newsletter"}}, "warnings": []string{"newsletter email cannot be recalled once sent"}})
		return
	}
	jobObj, err := s.apiEnqueueJob(r.Context(), jobs.KindSendNewsletter, articlesvc.NewsletterPayload{ArticleID: article.ID}, time.Now().UTC())
	if err != nil {
		s.apiInternalError(w, r, "api enqueue newsletter", err)
		return
	}
	var jobsOut []map[string]any
	if jobObj != nil {
		jobsOut = append(jobsOut, jobObj)
	}
	writeAPIJSON(w, http.StatusAccepted, map[string]any{"article_id": article.ID, "jobs": jobsOut})
}

func (s *Server) apiArticleFetchComments(w http.ResponseWriter, r *http.Request) {
	article, ok := s.apiArticleForWrite(w, r)
	if !ok {
		return
	}
	posts, err := s.Q.ListFetchableSocialPosts(r.Context(), article.ID)
	if err != nil {
		s.apiInternalError(w, r, "api list fetchable social posts", err)
		return
	}
	var platforms []string
	for _, post := range posts {
		switch post.Platform {
		case "mastodon", "bluesky", "twitter":
			platforms = append(platforms, post.Platform)
		}
	}
	if len(platforms) == 0 {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "no fetchable social posts found for this article", nil, "Crosspost the article or record a social URL first.")
		return
	}
	if apiDryRun(r) {
		effects := []string{}
		for _, platform := range platforms {
			effects = append(effects, "fetch_comments:"+platform)
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "fetch_comments", "id": article.ID, "effects": effects}, "warnings": nil})
		return
	}
	now := time.Now().UTC()
	jobsOut := make([]map[string]any, 0, len(platforms))
	for _, platform := range platforms {
		jobObj, err := s.apiEnqueueJob(r.Context(), jobs.KindFetchSocialComments, articlesvc.FetchCommentsPayload{ArticleID: article.ID, Platform: platform}, now)
		if err != nil {
			s.apiInternalError(w, r, "api enqueue comment fetch", err)
			return
		}
		if jobObj != nil {
			jobsOut = append(jobsOut, jobObj)
		}
	}
	writeAPIJSON(w, http.StatusAccepted, map[string]any{"article_id": article.ID, "jobs": jobsOut})
}

func (s *Server) apiEnqueueJob(ctx context.Context, kind string, payload any, runAt time.Time) (map[string]any, error) {
	id, err := s.Enqueuer().Enqueue(ctx, kind, payload, runAt)
	if err != nil {
		return nil, err
	}
	job, err := s.Q.GetJobRunByID(ctx, id)
	if err != nil {
		return nil, nil
	}
	return apiJobMap(job), nil
}

func (s *Server) writeAPIActionArticle(w http.ResponseWriter, r *http.Request, article query.Article, highWater int64) {
	obj, err := s.apiArticleMap(r.Context(), r, article, true, nil)
	if err != nil {
		s.apiInternalError(w, r, "api render action article", err)
		return
	}
	jobsOut, err := s.apiJobsForArticleAfter(r.Context(), highWater, article.ID)
	if err != nil {
		s.apiInternalError(w, r, "api list action jobs", err)
		return
	}
	if len(jobsOut) > 0 {
		obj["jobs"] = jobsOut
	}
	setAPIETag(w, article.LockVersion)
	writeAPIJSON(w, http.StatusAccepted, obj)
}

type apiBatchInput struct {
	Action string   `json:"action"`
	IDs    []int64  `json:"ids"`
	Tags   []string `json:"tags"`
}

// apiArticlesBatch implements the small batch surface agents need for bulk
// drafts: publish/unpublish/trash/add_tags, with per-id results instead of an
// all-or-nothing failure.
func (s *Server) apiArticlesBatch(w http.ResponseWriter, r *http.Request) {
	var input apiBatchInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	if len(input.IDs) == 0 {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "ids is required", map[string]string{"ids": "select at least one article id"}, "Send ids as an array of numeric article ids.")
		return
	}
	var target domain.Status
	switch input.Action {
	case "publish":
		target = domain.StatusPublish
	case "unpublish":
		target = domain.StatusDraft
	case "trash":
		target = domain.StatusTrash
	case "add_tags":
		hasTag := false
		for _, name := range input.Tags {
			if strings.TrimSpace(name) != "" {
				hasTag = true
				break
			}
		}
		if !hasTag {
			writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "tags is required for add_tags", map[string]string{"tags": "select at least one non-blank tag"}, "Send tags as an array of names; missing tags are created.")
			return
		}
	default:
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "unknown batch action", map[string]string{"action": "use publish, unpublish, trash or add_tags"}, "Choose one of the documented batch actions.")
		return
	}

	// The dry-run check comes BEFORE FindOrCreateByNames on purpose: that call
	// creates missing tags, and a dry run must not write anything.
	dry := apiDryRun(r)
	var tagIDs []int64
	if input.Action == "add_tags" && !dry {
		var err error
		tagIDs, err = tagsvc.FindOrCreateByNames(r.Context(), s.Q, input.Tags)
		if err != nil {
			s.apiInternalError(w, r, "api batch create tags", err)
			return
		}
	}
	results := make([]map[string]any, 0, len(input.IDs))
	now := time.Now()
	for _, id := range input.IDs {
		result := map[string]any{"id": id}
		article, err := s.Q.GetAdminArticleByID(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			result["ok"] = false
			result["error"] = "not_found"
			results = append(results, result)
			continue
		}
		if err != nil {
			s.apiInternalError(w, r, "api batch load article", err)
			return
		}
		if input.Action == "publish" && domain.Status(article.Status) == domain.StatusSchedule && (article.ScheduledSendNewsletter == 1 || len(articlesvc.ParseScheduledPlatforms(article.ScheduledCrosspostPlatforms)) > 0) && !apiTokenHasScope(r, apiScopeFull) {
			result["ok"] = false
			result["error"] = "forbidden_scope"
			results = append(results, result)
			continue
		}
		if dry {
			result["ok"] = true
			result["would"] = input.Action
			results = append(results, result)
			continue
		}
		switch input.Action {
		case "add_tags":
			if err := s.apiBatchAddTags(r.Context(), article.ID, tagIDs, now.Unix()); err != nil {
				s.Log.Error("api batch add tag", "article_id", article.ID, "error", err)
				result["ok"] = false
				result["error"] = "internal_error"
			} else {
				result["ok"] = true
			}
		default:
			if _, err := articlesvc.TransitionStatus(r.Context(), s.DB, article.ID, target, now); err != nil {
				result["ok"] = false
				if errors.Is(err, sql.ErrNoRows) {
					result["error"] = "not_found"
				} else {
					s.Log.Error("api batch transition article", "article_id", article.ID, "action", input.Action, "error", err)
					result["error"] = "internal_error"
				}
			} else {
				result["ok"] = true
			}
		}
		results = append(results, result)
	}
	if dry {
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": input.Action, "count": len(input.IDs)}, "results": results})
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"action": input.Action, "results": results})
}

func (s *Server) apiBatchAddTags(ctx context.Context, articleID int64, tagIDs []int64, nowUnix int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	qtx := query.New(tx)
	for _, tagID := range tagIDs {
		if err := qtx.InsertArticleTag(ctx, query.InsertArticleTagParams{ArticleID: articleID, TagID: tagID, CreatedAt: nowUnix, UpdatedAt: nowUnix}); err != nil {
			return err
		}
	}
	if err := qtx.TouchArticleByID(ctx, query.TouchArticleByIDParams{UpdatedAt: nowUnix, ID: articleID}); err != nil {
		return err
	}
	return tx.Commit()
}
