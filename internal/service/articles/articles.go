// Package articles holds the article domain logic ported from
// app/models/article.rb: slug/excerpt syncing, validations, schedule
// snapshots, and the save-time side effects (schedule publication job,
// crosspost, newsletter, tag list, social media posts).
package articles

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"rables/internal/db/query"
	"rables/internal/domain"
	"rables/internal/jobs"
	"rables/internal/service/htmlarchive"
	"rables/internal/service/media"
	tagsvc "rables/internal/service/tags"
)

// CrosspostPlatforms mirrors Article::CROSSPOST_PLATFORMS. The order drives
// snapshot serialization and crosspost iteration.
var CrosspostPlatforms = []string{"mastodon", "twitter", "bluesky", "xiaohongshu"}

// Job payloads. The keys mirror the Rails job arguments so later tasks
// (publish worker, crosspost worker) can rely on them.
type (

	// PublishArticlePayload is the kind=publish_article payload
	// (PublishScheduledArticlesJob arguments: article id).
	PublishArticlePayload struct {
		ArticleID int64 `json:"article_id"`
	}

	// CrosspostPayload is the kind=crosspost payload (CrosspostArticleJob
	// arguments: article id, platform, requested_at).
	CrosspostPayload struct {
		ArticleID   int64  `json:"article_id"`
		Platform    string `json:"platform"`
		RequestedAt int64  `json:"requested_at"`
	}

	// NewsletterPayload is the kind=send_newsletter payload
	// (NativeNewsletterSenderJob / ListmonkSenderJob argument; the provider
	// is resolved from newsletter_settings when the job runs).
	NewsletterPayload struct {
		ArticleID int64 `json:"article_id"`
	}

	// FetchCommentsPayload is the kind=fetch_social_comments payload for the
	// admin per-article fetch; ArticleID narrows the platform-wide cron
	// fetch (Scheduler uses {"platform": ...} only) to one article.
	FetchCommentsPayload struct {
		ArticleID int64  `json:"article_id,omitempty"`
		Platform  string `json:"platform"`
	}
)

// SaveParams carries the parsed article form (Admin::ArticlesController
// article_params). Crosspost and SocialURLs hold one entry per submitted
// platform checkbox / URL field; a missing key means the field was not part
// of the submission.
type SaveParams struct {
	Title           string
	Slug            string
	ContentType     string // domain.ContentTypeHTML | ContentTypeMarkdown | ContentTypeHTMLArchive (a legacy rich_text submission stores as html)
	ContentHTML     string // raw rich-text body, raw html_content, or markdown source
	Description     string
	MetaTitle       string
	MetaImage       string
	MetaDescription string
	SourceAuthor    string
	SourceURL       string
	SourceContent   string
	Status          domain.Status
	Comment         bool
	CreatedAt       time.Time  // zero mirrors article_params: blank => Time.current
	ScheduledAt     *time.Time // nil when the form field is blank
	SendNewsletter  bool
	Crosspost       map[string]bool
	TagList         string
	SocialURLs      map[string]string
	// Archive validation inputs for ContentTypeHTMLArchive (the archive body
	// never passes through here): ArchiveProvided reports a fresh ZIP was
	// uploaded and validated into staging, HasExistingArchive that the stored
	// record already has one on disk. At least one must be true.
	ArchiveProvided    bool
	HasExistingArchive bool
	Now                time.Time // zero => time.Now
	// IfMatchVersion is the optimistic-locking version the caller read the
	// article at (the API's If-Match ETag). nil means unconditional; when set,
	// the UPDATE is conditional on the row still being at that version — the
	// check and the write are one atomic statement, so a concurrent writer
	// surfaces as ErrLockConflict instead of silently overwriting.
	IfMatchVersion *int64
}

// ParseStatus maps the form status string to the domain enum; ok is false
// for unknown values.
func ParseStatus(s string) (domain.Status, bool) {
	switch s {
	case "draft":
		return domain.StatusDraft, true
	case "publish":
		return domain.StatusPublish, true
	case "schedule":
		return domain.StatusSchedule, true
	case "trash":
		return domain.StatusTrash, true
	case "shared":
		return domain.StatusShared, true
	}
	return 0, false
}

// SplitTagList mirrors the names_string.split(",") of
// Tag.find_or_create_by_names.
func SplitTagList(s string) []string {
	if domain.IsBlank(s) {
		return nil
	}
	return strings.Split(s, ",")
}

// ParseScheduledPlatforms ports normalize_crosspost_platforms for the stored
// JSON snapshot: known platforms only, deduped, in CROSSPOST_PLATFORMS order.
func ParseScheduledPlatforms(raw string) []string {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		// normalize_crosspost_platforms falls back to a comma split.
		values = strings.Split(raw, ",")
	}
	selected := map[string]bool{}
	for _, v := range values {
		selected[strings.TrimSpace(v)] = true
	}
	var out []string
	for _, platform := range CrosspostPlatforms {
		if selected[platform] {
			out = append(out, platform)
		}
	}
	return out
}

// Save creates (existing == nil) or updates an article, mirroring Article's
// before_validation chain (slug, excerpt, snapshot sync), validations, and
// after_save side effects (schedule_publication, handle_crosspost,
// handle_newsletter). It returns the Rails full-message validation failures;
// when they are non-empty nothing was written. All writes and job enqueues
// commit in one transaction, like the Rails save wrapped around after_save.
func Save(ctx context.Context, db *sql.DB, existing *query.Article, p SaveParams) (query.Article, []string, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return query.Article{}, nil, err
	}
	defer tx.Rollback()
	article, validationErrs, err := saveInTx(ctx, query.New(tx), existing, p)
	if err != nil || len(validationErrs) > 0 {
		return article, validationErrs, err
	}
	if err := tx.Commit(); err != nil {
		return query.Article{}, nil, err
	}
	return article, nil, nil
}

// SaveInTx is Save inside a caller-controlled transaction. It is primarily
// for API dry runs: the caller can exercise every validation and write path,
// then roll the transaction back so nothing persists. Callers that commit are
// responsible for doing so exactly once.
func SaveInTx(ctx context.Context, tx *sql.Tx, existing *query.Article, p SaveParams) (query.Article, []string, error) {
	return saveInTx(ctx, query.New(tx), existing, p)
}

// saveInTx implements Save against qtx, whose caller owns the transaction
// boundary. Validation reads go through the same transaction so a dry run
// sees exactly what the committing save would see.
func saveInTx(ctx context.Context, qtx *query.Queries, existing *query.Article, p SaveParams) (query.Article, []string, error) {
	now := p.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()

	var excludeID int64
	if existing != nil {
		excludeID = existing.ID
	}
	exists := func(candidate string) bool {
		n, err := qtx.CountAdminArticlesBySlug(ctx, query.CountAdminArticlesBySlugParams{
			Slug: sql.NullString{String: candidate, Valid: true},
			ID:   excludeID,
		})
		return err == nil && n > 0
	}

	slug := domain.GenerateSlug(p.Slug, p.Title, now, exists)
	// Markdown articles store the source in content_markdown and the rendered
	// HTML in content_html, so the sanitize/lazy-load write path and every
	// content_html reader (public page, feed, newsletter, crosspost) treat
	// them exactly like rich-text articles. Raw html articles skip that pass:
	// content_type keeps only the "skip sanitize" semantic (0001), so the
	// admin-entered HTML is stored verbatim. html_archive articles store no
	// body at all: the content is the extracted ZIP on disk, iframe-embedded
	// by the public templates; content_html stays NULL and feed/newsletter/
	// crosspost fall back to the title/description.
	isMarkdown := p.ContentType == string(domain.ContentTypeMarkdown)
	isArchive := p.ContentType == string(domain.ContentTypeHTMLArchive)
	body := p.ContentHTML
	if isMarkdown {
		body = domain.RenderMarkdown(body)
	}
	contentHTML := body
	if p.ContentType != string(domain.ContentTypeHTML) && !isArchive {
		contentHTML = domain.AddLazyLoading(domain.SanitizeHTML(body))
	}
	if isArchive {
		contentHTML = ""
	}
	excerpt := domain.BuildExcerpt(p.Description, contentHTML)

	var errs []string
	// A handwritten slug of only dots strips to "" in GenerateSlug; stored as
	// a NULL slug, the article would be unreachable from routes and admin.
	if domain.IsBlank(slug) {
		errs = append(errs, "Slug can't be blank")
	}
	// GenerateSlug already strips URL-unsafe chars (CleanSlug); this guards
	// against any future path letting one through, which would break the
	// public route and admin links embedding the slug in a URL path.
	if !domain.IsValidSlug(slug) {
		errs = append(errs, "Slug is invalid")
	}
	if exists(slug) {
		errs = append(errs, "Slug has already been taken")
	}
	// Admin batch actions are reserved too: POST /admin/posts/batch_destroy
	// is a static chi route, so it would swallow the update (POST
	// /admin/posts/{id}) of an article slugged "batch_destroy".
	if domain.IsReservedSlug(slug) || slices.Contains(domain.AdminArticleBatchSlugs, slug) {
		errs = append(errs, "Slug is reserved")
	}
	if p.Status == domain.StatusSchedule && p.ScheduledAt == nil {
		errs = append(errs, "Scheduled at can't be blank")
	}
	switch {
	case p.ContentType == string(domain.ContentTypeHTML):
		if domain.IsBlank(p.ContentHTML) {
			errs = append(errs, "Html content can't be blank")
		}
	case isMarkdown:
		if domain.IsBlank(p.ContentHTML) {
			errs = append(errs, "Content can't be blank")
		}
	case isArchive:
		// The archive ZIP is validated and staged by the handler before Save;
		// a create needs the upload, an update may keep the stored tree.
		if !p.ArchiveProvided && !p.HasExistingArchive {
			errs = append(errs, "Archive file can't be blank")
		}
	case !domain.HasContent(contentHTML):
		errs = append(errs, "Content can't be blank")
	}
	if len(errs) > 0 {
		return query.Article{}, errs, nil
	}

	// sync_scheduled_crosspost_platforms / sync_scheduled_newsletter_selection.
	platformsJSON := "[]"
	var sendNewsletter int64
	if p.Status == domain.StatusSchedule {
		platforms := SelectedPlatforms(p.Crosspost)
		b, err := json.Marshal(platforms)
		if err != nil {
			return query.Article{}, nil, err
		}
		platformsJSON = string(b)
		if p.SendNewsletter {
			sendNewsletter = 1
		}
	}

	createdAt := p.CreatedAt
	if createdAt.IsZero() {
		// A blank/unparseable created_at means "keep the stored value" on
		// update; only a create falls back to now.
		if existing != nil {
			createdAt = time.Unix(existing.CreatedAt, 0).UTC()
		} else {
			createdAt = now
		}
	}
	var scheduledAt sql.NullInt64
	if p.ScheduledAt != nil {
		scheduledAt = sql.NullInt64{Int64: p.ScheduledAt.UTC().Unix(), Valid: true}
	}
	comment := int64(0)
	if p.Comment {
		comment = 1
	}

	nowUnix := now.Unix()

	// Markdown source is kept only while the article is markdown; switching
	// to another content type clears it.
	var contentMarkdown sql.NullString
	if isMarkdown {
		contentMarkdown = nullString(p.ContentHTML)
	}

	columns := query.CreateArticleParams{
		Title:                       nullString(p.Title),
		Slug:                        nullString(slug),
		ContentHtml:                 nullString(contentHTML),
		ContentType:                 contentTypeOrDefault(p.ContentType),
		ContentMarkdown:             contentMarkdown,
		Description:                 nullString(p.Description),
		Excerpt:                     nullString(excerpt),
		MetaDescription:             nullString(p.MetaDescription),
		MetaTitle:                   nullString(p.MetaTitle),
		MetaImage:                   nullString(p.MetaImage),
		SourceAuthor:                nullString(p.SourceAuthor),
		SourceUrl:                   nullString(p.SourceURL),
		SourceContent:               nullString(p.SourceContent),
		Status:                      int64(p.Status),
		Comment:                     comment,
		ScheduledAt:                 scheduledAt,
		ScheduledCrosspostPlatforms: platformsJSON,
		ScheduledSendNewsletter:     sendNewsletter,
		CreatedAt:                   createdAt.Unix(),
		UpdatedAt:                   nowUnix,
	}
	var article query.Article
	var err error
	if existing == nil {
		article, err = qtx.CreateArticle(ctx, columns)
	} else {
		article, err = qtx.UpdateArticle(ctx, query.UpdateArticleParams{
			Title:                       columns.Title,
			Slug:                        columns.Slug,
			ContentHtml:                 columns.ContentHtml,
			ContentType:                 columns.ContentType,
			ContentMarkdown:             columns.ContentMarkdown,
			Description:                 columns.Description,
			Excerpt:                     columns.Excerpt,
			MetaDescription:             columns.MetaDescription,
			MetaTitle:                   columns.MetaTitle,
			MetaImage:                   columns.MetaImage,
			SourceAuthor:                columns.SourceAuthor,
			SourceUrl:                   columns.SourceUrl,
			SourceContent:               columns.SourceContent,
			Status:                      columns.Status,
			Comment:                     columns.Comment,
			ScheduledAt:                 columns.ScheduledAt,
			ScheduledCrosspostPlatforms: columns.ScheduledCrosspostPlatforms,
			ScheduledSendNewsletter:     columns.ScheduledSendNewsletter,
			CreatedAt:                   columns.CreatedAt,
			UpdatedAt:                   columns.UpdatedAt,
			ID:                          existing.ID,
			LockVersionCheck:            domain.LockVersionCheck(p.IfMatchVersion),
		})
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) && existing != nil && p.IfMatchVersion != nil {
			// Still inside the immediate write transaction: distinguish a
			// concurrent delete (sql.ErrNoRows) from a lock_version bump
			// (ErrLockConflict) without a racy follow-up lookup in the handler.
			if _, lookErr := qtx.GetAdminArticleByID(ctx, existing.ID); errors.Is(lookErr, sql.ErrNoRows) {
				return query.Article{}, nil, sql.ErrNoRows
			} else if lookErr != nil {
				return query.Article{}, nil, lookErr
			}
			return query.Article{}, nil, domain.ErrLockConflict
		}
		if isUniqueViolation(err) {
			// Lost a slug race; report it like the uniqueness validation.
			return query.Article{}, []string{"Slug has already been taken"}, nil
		}
		return query.Article{}, nil, err
	}

	// tag_list=: reset the join rows from the submitted list.
	tagIDs, err := tagsvc.FindOrCreateByNames(ctx, qtx, SplitTagList(p.TagList))
	if err != nil {
		return query.Article{}, nil, err
	}
	if err := qtx.DeleteArticleTagsByArticleID(ctx, article.ID); err != nil {
		return query.Article{}, nil, err
	}
	for _, tagID := range tagIDs {
		if err := qtx.InsertArticleTag(ctx, query.InsertArticleTagParams{
			ArticleID: article.ID, TagID: tagID, CreatedAt: nowUnix, UpdatedAt: nowUnix,
		}); err != nil {
			return query.Article{}, nil, err
		}
	}

	// social_media_posts nested attributes: blank url destroys the row
	// (cleanup_empty_social_media_posts), otherwise upsert.
	for _, platform := range CrosspostPlatforms {
		url, ok := p.SocialURLs[platform]
		if !ok {
			continue
		}
		if domain.IsBlank(url) {
			err = qtx.DeleteSocialMediaPost(ctx, query.DeleteSocialMediaPostParams{ArticleID: article.ID, Platform: platform})
		} else {
			err = qtx.UpsertSocialMediaPost(ctx, query.UpsertSocialMediaPostParams{
				ArticleID: article.ID, Platform: platform, Url: strings.TrimSpace(url),
				CreatedAt: nowUnix, UpdatedAt: nowUnix,
			})
		}
		if err != nil {
			return query.Article{}, nil, err
		}
	}

	// after_save :schedule_publication — cancel_old_jobs then set(wait_until:).
	if p.Status == domain.StatusSchedule && p.ScheduledAt != nil {
		if err := CancelQueuedPublishJobs(ctx, qtx, article.ID); err != nil {
			return query.Article{}, nil, err
		}
		if err := enqueueTx(ctx, qtx, now, jobs.KindPublishArticle, PublishArticlePayload{ArticleID: article.ID}, *p.ScheduledAt); err != nil {
			return query.Article{}, nil, err
		}
	}
	// after_save :handle_crosspost / :handle_newsletter.
	if p.Status == domain.StatusPublish {
		if err := EnqueuePublishEffects(ctx, qtx, article.ID, p.Crosspost, p.SendNewsletter, now); err != nil {
			return query.Article{}, nil, err
		}
	}

	return article, nil, nil
}

// TransitionEffects optionally overrides the publish-time side effects used
// by TransitionStatusWithEffects. Override false keeps the model behavior:
// publishing a scheduled article restores its stored crosspost/newsletter
// snapshot. Override true uses exactly Crosspost and SendNewsletter, which the
// JSON API needs when the caller explicitly selects distribution channels.
type TransitionEffects struct {
	Crosspost      map[string]bool
	SendNewsletter bool
	Override       bool
	// IfMatchVersion mirrors SaveParams.IfMatchVersion: a non-nil value makes
	// the status UPDATE conditional on the row still being at that lock
	// version, surfacing a concurrent writer as ErrLockConflict.
	IfMatchVersion *int64
}

// TransitionStatus ports the status-only updates behind the publish /
// unpublish / destroy (to trash) controller actions: update(status: ...) with
// no other attributes. The schedule snapshots are cleared (sync callbacks),
// and publishing a scheduled article restores the snapshot selections so
// handle_crosspost / handle_newsletter fire for them.
func TransitionStatus(ctx context.Context, db *sql.DB, id int64, target domain.Status, now time.Time) (query.Article, error) {
	return TransitionStatusWithEffects(ctx, db, id, target, now, TransitionEffects{})
}

// TransitionStatusWithEffects is TransitionStatus with an explicit
// publish-effects override for API callers.
func TransitionStatusWithEffects(ctx context.Context, db *sql.DB, id int64, target domain.Status, now time.Time, effects TransitionEffects) (query.Article, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return query.Article{}, err
	}
	defer tx.Rollback()
	qtx := query.New(tx)

	existing, err := qtx.GetAdminArticleByID(ctx, id)
	if err != nil {
		return query.Article{}, err
	}
	now = now.UTC()

	crosspost := map[string]bool{}
	sendNewsletter := false
	if target == domain.StatusPublish {
		if effects.Override {
			crosspost = effects.Crosspost
			sendNewsletter = effects.SendNewsletter
		} else if domain.Status(existing.Status) == domain.StatusSchedule {
			for _, platform := range ParseScheduledPlatforms(existing.ScheduledCrosspostPlatforms) {
				crosspost[platform] = true
			}
			sendNewsletter = existing.ScheduledSendNewsletter == 1
		}
	}

	article, err := qtx.UpdateArticleStatus(ctx, query.UpdateArticleStatusParams{
		Status:                      int64(target),
		ScheduledCrosspostPlatforms: "[]",
		ScheduledSendNewsletter:     0,
		UpdatedAt:                   now.Unix(),
		ID:                          id,
		LockVersionCheck:            domain.LockVersionCheck(effects.IfMatchVersion),
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) && effects.IfMatchVersion != nil {
			return query.Article{}, domain.ErrLockConflict
		}
		return query.Article{}, err
	}
	if target != domain.StatusSchedule {
		if err := CancelQueuedPublishJobs(ctx, qtx, id); err != nil {
			return query.Article{}, err
		}
	}
	if target == domain.StatusPublish {
		if err := EnqueuePublishEffects(ctx, qtx, id, crosspost, sendNewsletter, now); err != nil {
			return query.Article{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return query.Article{}, err
	}
	return article, nil
}

// Destroy removes the article with its dependent rows (dependent: :destroy on
// comments, article_tags, social_media_posts) and drops any queued
// publish_article job for it. Attached media follow has_rich_text's dependent
// purge: the article's attachment rows go, and a file left without any
// reference is deleted (variants first — files.variant_of
// references the original under foreign_keys enforcement) with its disk blob
// unlinked after commit. A file still referenced elsewhere — attached to
// another record, used by a static_files entry, or embedded by its
// /files/<key> URL in any stored content — keeps its row, its variants and
// its blob.
// ifMatchVersion mirrors SaveParams.IfMatchVersion: a non-nil value makes the
// delete conditional on the article still being at that lock version,
// returning ErrLockConflict when a concurrent writer won.
func Destroy(ctx context.Context, db *sql.DB, id int64, dataDir string, ifMatchVersion *int64) error {
	q := query.New(db)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	qtx := q.WithTx(tx)

	if err := qtx.DeleteCommentsForArticle(ctx, query.DeleteCommentsForArticleParams{
		CommentableID: sql.NullInt64{Int64: id, Valid: true},
		ArticleID:     sql.NullInt64{Int64: id, Valid: true},
	}); err != nil {
		return err
	}
	if err := qtx.DeleteArticleTagsByArticleID(ctx, id); err != nil {
		return err
	}
	if err := qtx.DeleteSocialMediaPostsByArticleID(ctx, id); err != nil {
		return err
	}
	// Delete the article row up front: the content-reference check in the
	// file sweep below must not count the doomed article's own body. The
	// version guard lives on this statement: a concurrent writer since the
	// caller's read makes it affect 0 rows and the whole transaction rolls
	// back before any dependent row is touched.
	affected, err := qtx.DeleteArticle(ctx, query.DeleteArticleParams{ID: id, LockVersionCheck: domain.LockVersionCheck(ifMatchVersion)})
	if err != nil {
		return err
	}
	if affected == 0 {
		if ifMatchVersion != nil {
			if _, lookErr := qtx.GetAdminArticleByID(ctx, id); errors.Is(lookErr, sql.ErrNoRows) {
				return sql.ErrNoRows
			} else if lookErr != nil {
				return lookErr
			}
			return domain.ErrLockConflict
		}
		return sql.ErrNoRows
	}

	type fileRef struct {
		id  int64
		key string
	}
	var doomed []fileRef // file rows deleted in the tx, unlinked after commit
	attached, err := qtx.ListAttachmentFilesForRecord(ctx, query.ListAttachmentFilesForRecordParams{
		RecordType: "Article",
		RecordID:   id,
	})
	if err != nil {
		return err
	}
	if err := qtx.DeleteAttachmentsForRecord(ctx, query.DeleteAttachmentsForRecordParams{
		RecordType: "Article",
		RecordID:   id,
	}); err != nil {
		return err
	}
	for _, f := range attached {
		referenced, err := fileReferenced(ctx, qtx, f.ID, f.Key)
		if err != nil {
			return err
		}
		if referenced {
			continue // still referenced elsewhere: keep row, variants and blob
		}
		variants, err := qtx.ListFileVariants(ctx, sql.NullInt64{Int64: f.ID, Valid: true})
		if err != nil {
			return err
		}
		refs := make([]fileRef, 0, len(variants))
		shared := false
		for _, v := range variants {
			vReferenced, err := fileReferenced(ctx, qtx, v.ID, v.Key)
			if err != nil {
				return err
			}
			if vReferenced {
				// A variant that is itself referenced pins its original via
				// files.variant_of: keep the whole family.
				shared = true
				break
			}
			refs = append(refs, fileRef{id: v.ID, key: v.Key})
		}
		if shared {
			continue
		}
		for _, ref := range refs {
			if err := qtx.DeleteFile(ctx, ref.id); err != nil {
				return err
			}
			doomed = append(doomed, ref)
		}
		if err := qtx.DeleteFile(ctx, f.ID); err != nil {
			return err
		}
		doomed = append(doomed, fileRef{id: f.ID, key: f.Key})
	}

	if err := CancelQueuedPublishJobs(ctx, qtx, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	// Disk blobs are removed only after the transaction commits; failures are
	// logged, never fatal. Only well-formed keys ever reach a disk path. The
	// html_archive tree (a no-op RemoveAll for other content types) goes with
	// the same best-effort rule.
	for _, ref := range doomed {
		if !media.ValidKey(ref.key) {
			slog.Warn("articles: skip blob removal, unsafe key", "key", ref.key)
			continue
		}
		path := filepath.Join(dataDir, "files", ref.key[0:2], ref.key[2:4], ref.key)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("articles: remove destroyed article blob", "key", ref.key, "error", err)
		}
	}
	if err := htmlarchive.Remove(dataDir, htmlarchive.Article, id); err != nil {
		slog.Warn("articles: remove destroyed article archive", "id", id, "error", err)
	}
	return nil
}

// fileReferenced reports whether a files row is still referenced by an
// attachment, a static_files entry or a /files/<key> URL in stored content.
// static_files.file_id references files(id) under foreign_keys enforcement,
// and a database import can merge a static file onto a row that is also
// attached to a record, so both count; content embeds files by URL without
// any attachment row (the model ReapOrphanFiles already uses), so a URL
// reuse in another article, page, comment, setting or redirect counts too.
func fileReferenced(ctx context.Context, q *query.Queries, id int64, key string) (bool, error) {
	attached, err := q.CountAttachmentsForFile(ctx, id)
	if err != nil {
		return false, err
	}
	static, err := q.CountStaticFilesForFile(ctx, id)
	if err != nil {
		return false, err
	}
	content, err := q.CountFileKeyContentReferences(ctx, sql.NullString{String: key, Valid: true})
	if err != nil {
		return false, err
	}
	return attached+static+content > 0, nil
}

// CancelQueuedPublishJobs drops queued publish_article rows for the article
// (PublishScheduledArticlesJob.cancel_old_jobs).
func CancelQueuedPublishJobs(ctx context.Context, q *query.Queries, articleID int64) error {
	runs, err := q.ListQueuedJobRunsByKind(ctx, jobs.KindPublishArticle)
	if err != nil {
		return err
	}
	for _, run := range runs {
		var payload PublishArticlePayload
		if !run.Payload.Valid || json.Unmarshal([]byte(run.Payload.String), &payload) != nil {
			continue
		}
		if payload.ArticleID == articleID {
			if err := q.DeleteJobRun(ctx, run.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// SelectedPlatforms normalizes the checkbox map to CROSSPOST_PLATFORMS order.
func SelectedPlatforms(crosspost map[string]bool) []string {
	out := []string{}
	for _, platform := range CrosspostPlatforms {
		if crosspost[platform] {
			out = append(out, platform)
		}
	}
	return out
}

// EnqueuePublishEffects ports handle_crosspost and handle_newsletter: one
// crosspost job per selected, enabled platform (xiaohongshu is log-only in
// Rails and never enqueued), and one send_newsletter job when the newsletter
// is selected and ready.
//
// A selected platform whose post URL is already recorded is skipped: the
// article is already distributed there — a twitter-sync archive carries its
// tweet URL, a successful crosspost records its post URL — so saving with the
// box checked must never publish a duplicate. To re-post deliberately, clear
// the URL field first (Save deletes the row) or use the batch Crosspost
// action.
func EnqueuePublishEffects(ctx context.Context, q *query.Queries, articleID int64, crosspost map[string]bool, sendNewsletter bool, now time.Time) error {
	for _, platform := range CrosspostPlatforms {
		if !crosspost[platform] {
			continue
		}
		enabled, err := CrosspostEnabled(ctx, q, platform)
		if err != nil {
			return err
		}
		if !enabled || platform == "xiaohongshu" {
			continue
		}
		posted, err := socialPostRecorded(ctx, q, articleID, platform)
		if err != nil {
			return err
		}
		if posted {
			continue
		}
		if err := enqueueTx(ctx, q, now, jobs.KindCrosspost, CrosspostPayload{
			ArticleID: articleID, Platform: platform, RequestedAt: now.Unix(),
		}, now); err != nil {
			return err
		}
	}
	if sendNewsletter {
		ready, err := NewsletterReady(ctx, q)
		if err != nil {
			return err
		}
		if ready {
			if err := enqueueTx(ctx, q, now, jobs.KindSendNewsletter, NewsletterPayload{ArticleID: articleID}, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// CrosspostEnabled mirrors Crosspost.find_by(platform:)&.enabled?.
func CrosspostEnabled(ctx context.Context, q *query.Queries, platform string) (bool, error) {
	row, err := q.GetCrosspostByPlatform(ctx, platform)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return row.Enabled == 1, nil
}

// socialPostRecorded reports whether the article already has a
// social_media_posts row with a URL for the platform.
func socialPostRecorded(ctx context.Context, q *query.Queries, articleID int64, platform string) (bool, error) {
	posts, err := q.ListFetchableSocialPostsByPlatform(ctx, query.ListFetchableSocialPostsByPlatformParams{
		ArticleID: articleID, Platform: platform,
	})
	if err != nil {
		return false, err
	}
	return len(posts) > 0, nil
}

// NewsletterReady mirrors NewsletterSetting#enabled? && #configured?.
func NewsletterReady(ctx context.Context, q *query.Queries) (bool, error) {
	ns, err := q.GetNewsletterSettings(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if ns.Enabled != 1 {
		return false, nil
	}
	if ns.Provider == "listmonk" {
		lm, err := q.GetListmonk(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return present(lm.ApiKey) && present(lm.Username) && present(lm.Url), nil
	}
	return present(ns.SmtpAddress) && ns.SmtpPort.Valid &&
		present(ns.SmtpUserName) && present(ns.SmtpPassword) && present(ns.FromEmail), nil
}

// NewsletterEnabled mirrors NewsletterSetting.instance.enabled? (a missing
// row is a new, disabled instance).
func NewsletterEnabled(ctx context.Context, q *query.Queries) (bool, error) {
	ns, err := q.GetNewsletterSettings(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return ns.Enabled == 1, nil
}

// enqueueTx inserts a queued job_runs row inside the article transaction,
// mirroring an after_save perform_later.
func enqueueTx(ctx context.Context, q *query.Queries, now time.Time, kind string, payload any, runAt time.Time) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = q.EnqueueJobRun(ctx, query.EnqueueJobRunParams{
		Kind:      kind,
		Payload:   sql.NullString{String: string(b), Valid: true},
		RunAt:     runAt.UTC().Unix(),
		CreatedAt: now.Unix(),
		UpdatedAt: now.Unix(),
	})
	return err
}

func present(s sql.NullString) bool { return s.Valid && s.String != "" }

func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: !domain.IsBlank(s)}
}

// contentTypeOrDefault normalizes the stored content_type: markdown, html and
// html_archive are written as-is. A legacy rich_text submission stores as
// html — its body is sanitized HTML, which is exactly what the html editor
// edits.
func contentTypeOrDefault(ct string) string {
	switch ct {
	case string(domain.ContentTypeMarkdown):
		return string(domain.ContentTypeMarkdown)
	case string(domain.ContentTypeHTMLArchive):
		return string(domain.ContentTypeHTMLArchive)
	}
	return string(domain.ContentTypeHTML)
}

// isUniqueViolation reports a SQLite UNIQUE constraint failure.
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
