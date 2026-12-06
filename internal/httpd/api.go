package httpd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"golang.org/x/time/rate"

	"rables/internal/db/query"
	"rables/internal/service/activity"
	"rables/internal/service/comments"
)

// API token scopes are hierarchical: read < write < full. The values are the
// exact strings stored in api_tokens.scope.
const (
	apiScopeRead  = "read"
	apiScopeWrite = "write"
	apiScopeFull  = "full"
)

// apiRateBurst is the per-token budget: 120 requests per minute.
const apiRateBurst = 120

// apiMaxJSONBody bounds JSON request bodies. Media uploads use maxUploadSize
// instead; this cap is generous enough for long Markdown articles without
// letting an agent stream an unbounded body into memory for idempotency.
const apiMaxJSONBody = 10 << 20

// apiIdempotencyTTL is how long a successful write response can be replayed.
const apiIdempotencyTTL = 24 * time.Hour

const apiTokenContextKey contextKey = "httpd.api_token"

// currentAPIToken returns the token attached by requireAPIAuth.
func currentAPIToken(r *http.Request) (query.ApiToken, bool) {
	tok, ok := r.Context().Value(apiTokenContextKey).(query.ApiToken)
	return tok, ok
}

// RegisterAPIRoutes mounts the agent-facing JSON API. It must be wired before
// the public article catch-all routes (/{slug}).
func RegisterAPIRoutes(r chi.Router, s *Server) {
	limiter := NewIPRateLimiter(rate.Every(time.Minute/apiRateBurst), apiRateBurst)
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(s.requireAPIAuth)
		r.Use(apiRateLimit(limiter))

		r.Get("/", s.apiIndex)
		r.Get("/me", s.apiMe)
		r.Get("/openapi.json", s.apiOpenAPI)
		r.Get("/docs.md", s.apiDocs)
		r.Get("/integrations", s.apiIntegrations)

		r.Route("/articles", func(r chi.Router) {
			r.Get("/", s.apiArticlesList)
			r.Get("/by-slug/{slug}", s.apiArticleBySlug)
			r.With(s.requireAPIScope(apiScopeWrite)).Put("/by-slug/{slug}", s.apiWrite(s.apiArticleUpsertBySlug))
			r.With(s.requireAPIScope(apiScopeWrite)).Post("/", s.apiWrite(s.apiArticleCreate))
			r.With(s.requireAPIScope(apiScopeWrite)).Post("/batch", s.apiWrite(s.apiArticlesBatch))
			r.Get("/{id}", s.apiArticleShow)
			r.With(s.requireAPIScope(apiScopeWrite)).Patch("/{id}", s.apiWrite(s.apiArticleUpdate))
			r.With(s.requireAPIScope(apiScopeWrite)).Delete("/{id}", s.apiWrite(s.apiArticleDelete))
			r.With(s.requireAPIScope(apiScopeWrite)).Post("/{id}/publish", s.apiWrite(s.apiArticlePublish))
			r.With(s.requireAPIScope(apiScopeWrite)).Post("/{id}/unpublish", s.apiWrite(s.apiArticleUnpublish))
			r.With(s.requireAPIScope(apiScopeWrite)).Post("/{id}/schedule", s.apiWrite(s.apiArticleSchedule))
			r.With(s.requireAPIScope(apiScopeFull)).Post("/{id}/crosspost", s.apiWrite(s.apiArticleCrosspost))
			r.With(s.requireAPIScope(apiScopeFull)).Post("/{id}/newsletter", s.apiWrite(s.apiArticleNewsletter))
			r.With(s.requireAPIScope(apiScopeWrite)).Post("/{id}/fetch_comments", s.apiWrite(s.apiArticleFetchComments))
		})

		r.Route("/tags", func(r chi.Router) {
			r.Get("/", s.apiTagsList)
			r.With(s.requireAPIScope(apiScopeWrite)).Post("/", s.apiWrite(s.apiTagCreate))
			r.With(s.requireAPIScope(apiScopeWrite)).Patch("/{id}", s.apiWrite(s.apiTagUpdate))
			r.With(s.requireAPIScope(apiScopeWrite)).Delete("/{id}", s.apiWrite(s.apiTagDelete))
		})

		r.Route("/media", func(r chi.Router) {
			r.Get("/", s.apiMediaList)
			r.With(s.requireAPIScope(apiScopeWrite)).Post("/", s.apiAudit(s.apiMediaUpload))
			r.With(s.requireAPIScope(apiScopeWrite)).Post("/from_url", s.apiWrite(s.apiMediaFromURL))
		})

		r.Post("/preview", s.apiPreview)

		// Jobs are write-side operational data: only write tokens enqueue them,
		// and payloads/errors of unrelated job kinds (import feed credentials,
		// local paths) must never be visible here, so both endpoints require
		// the write scope AND filter to the article-centric kinds in SQL.
		r.With(s.requireAPIScope(apiScopeWrite)).Get("/jobs", s.apiJobsList)
		r.With(s.requireAPIScope(apiScopeWrite)).Get("/jobs/{id}", s.apiJobShow)
	})
}

// requireAPIAuth authenticates Bearer rbl_... tokens. Unlike RequireAuth it
// always answers JSON 401; browsers do not send Authorization automatically,
// so no CSRF protection is needed beyond the existing Origin check.
func (s *Server) requireAPIAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		if len(header) < len("Bearer ") || !strings.EqualFold(header[:len("Bearer ")], "Bearer ") {
			writeAPIError(w, r, http.StatusUnauthorized, "unauthorized", "missing bearer token", nil, "Send Authorization: Bearer rbl_<token>. Create a token under /admin/api_tokens.")
			return
		}
		plain := strings.TrimSpace(header[len("Bearer "):])
		if plain == "" || len(plain) > 128 || !strings.HasPrefix(plain, "rbl_") {
			writeAPIError(w, r, http.StatusUnauthorized, "unauthorized", "invalid bearer token", nil, "Use the full token shown once when it was created.")
			return
		}
		tok, err := s.Q.GetActiveAPITokenByHash(r.Context(), sha256Hex([]byte(plain)))
		if errors.Is(err, sql.ErrNoRows) {
			writeAPIError(w, r, http.StatusUnauthorized, "unauthorized", "invalid or revoked bearer token", nil, "Create a new token under /admin/api_tokens.")
			return
		}
		if err != nil {
			s.apiInternalError(w, r, "authenticate api token", err)
			return
		}
		now := time.Now()
		if tok.ExpiresAt.Valid && tok.ExpiresAt.Int64 <= now.Unix() {
			writeAPIError(w, r, http.StatusUnauthorized, "unauthorized", "bearer token has expired", nil, "Create a new token under /admin/api_tokens.")
			return
		}
		// Touch at most once per minute per token; exact last-used bookkeeping is
		// useful for audit UX but must not turn every API read into a hot write.
		if !tok.LastUsedAt.Valid || now.Unix()-tok.LastUsedAt.Int64 >= 60 {
			ip := s.rateLimitKey(r)
			lastUsed := sql.NullInt64{Int64: now.Unix(), Valid: true}
			lastIP := sql.NullString{String: ip, Valid: ip != ""}
			if err := s.Q.TouchAPIToken(r.Context(), query.TouchAPITokenParams{
				LastUsedAt: lastUsed,
				LastUsedIp: lastIP,
				ID:         tok.ID,
			}); err != nil {
				s.Log.Warn("touch api token", "error", err)
			} else {
				tok.LastUsedAt = lastUsed
				tok.LastUsedIp = lastIP
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), apiTokenContextKey, tok)))
	})
}

func apiScopeRank(scope string) int {
	switch scope {
	case apiScopeRead:
		return 1
	case apiScopeWrite:
		return 2
	case apiScopeFull:
		return 3
	}
	return 0
}

// requireAPIScope enforces one hierarchical scope tier.
func (s *Server) requireAPIScope(required string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok, _ := currentAPIToken(r)
			if apiScopeRank(tok.Scope) < apiScopeRank(required) {
				writeAPIError(w, r, http.StatusForbidden, "forbidden_scope",
					fmt.Sprintf("this endpoint requires the %q scope", required),
					nil,
					fmt.Sprintf("Use a token with scope %q (current scope is %q).", required, tok.Scope))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// apiTokenHasScope is the handler-local form of requireAPIScope for actions
// whose scope depends on request parameters (permanent delete, distribution).
func apiTokenHasScope(r *http.Request, required string) bool {
	tok, _ := currentAPIToken(r)
	return apiScopeRank(tok.Scope) >= apiScopeRank(required)
}

func writeAPIScopeError(w http.ResponseWriter, r *http.Request, required string) {
	tok, _ := currentAPIToken(r)
	writeAPIError(w, r, http.StatusForbidden, "forbidden_scope",
		fmt.Sprintf("this action requires the %q scope", required), nil,
		fmt.Sprintf("Use a token with scope %q (current scope is %q), or retry without distribution/permanent-delete options.", required, tok.Scope))
}

// apiRateLimit applies the per-token bucket after authentication.
func apiRateLimit(limiter *IPRateLimiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok, _ := currentAPIToken(r)
			if !limiter.Allow("token:" + strconv.FormatInt(tok.ID, 10)) {
				w.Header().Set("Retry-After", "1")
				writeAPIError(w, r, http.StatusTooManyRequests, "rate_limited", "API rate limit exceeded", nil, "Retry after the number of seconds in the Retry-After header.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

type apiErrorPayload struct {
	Error apiErrorObject `json:"error"`
}

type apiErrorObject struct {
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	Fields    map[string]string `json:"fields,omitempty"`
	Hint      string            `json:"hint,omitempty"`
	RequestID string            `json:"request_id,omitempty"`
}

// writeAPIError renders the structured error shape shared by every endpoint.
func writeAPIError(w http.ResponseWriter, r *http.Request, status int, code, message string, fields map[string]string, hint string) {
	writeAPIJSON(w, status, apiErrorPayload{Error: apiErrorObject{
		Code:      code,
		Message:   message,
		Fields:    fields,
		Hint:      hint,
		RequestID: middleware.GetReqID(r.Context()),
	}})
}

func (s *Server) apiInternalError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	s.Log.Error(operation, "error", err, "request_id", middleware.GetReqID(r.Context()))
	writeAPIError(w, r, http.StatusInternalServerError, "internal_error", "internal server error", nil, "Retry later; if this persists, check the server logs with the request_id.")
}

// writeAPIJSON renders one JSON response. API responses are token-specific,
// so they are never cacheable.
func writeAPIJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// decodeAPIJSON decodes one JSON object with a body cap. allowEmpty permits
// action endpoints (publish/unpublish) to be called without a body.
func decodeAPIJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) bool {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			writeAPIError(w, r, http.StatusUnsupportedMediaType, "validation_failed", "Content-Type must be application/json", nil, "Send a JSON object with Content-Type: application/json.")
			return false
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, apiMaxJSONBody)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) && allowEmpty {
			return true
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeAPIError(w, r, http.StatusRequestEntityTooLarge, "validation_failed", "JSON body is too large", nil, fmt.Sprintf("Keep JSON bodies under %d bytes.", apiMaxJSONBody))
			return false
		}
		writeAPIError(w, r, http.StatusBadRequest, "validation_failed", "request body is not valid JSON", nil, "Send one JSON object. Check quotes, commas and trailing data.")
		return false
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		writeAPIError(w, r, http.StatusBadRequest, "validation_failed", "request body must contain exactly one JSON value", nil, "Remove data after the first JSON object.")
		return false
	}
	return true
}

// sha256Hex returns the lowercase hex SHA-256 digest of b.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// apiCaptureWriter buffers a JSON write response for idempotency storage.
// Header writes go directly to the underlying header map; only status/body are
// delayed until the handler has finished.
type apiCaptureWriter struct {
	http.ResponseWriter
	status      int
	body        bytes.Buffer
	wroteHeader bool
}

func (w *apiCaptureWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.status = status
	w.wroteHeader = true
}

func (w *apiCaptureWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(p)
}

func (w *apiCaptureWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// apiStatusWriter only observes the status for audit logging.
type apiStatusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *apiStatusWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.status = status
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *apiStatusWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the underlying writer so
// apiMediaUpload can clear request deadlines through apiAudit.
func (w *apiStatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// apiAudit wraps endpoints whose body cannot be buffered (multipart media) or
// that do not support idempotency, still recording every mutating request.
func (s *Server) apiAudit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		aw := &apiStatusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(aw, r)
		s.logAPIWrite(r, aw.status, aw.Header().Get("Idempotency-Replayed") == "true")
	}
}

// apiPendingStaleAfter is how long a pending idempotency reservation may
// live before it is treated as orphaned (its owner died between reservation
// and completion) and reclaimed. A request still legitimately running longer
// than this could double-execute, so the window is far above any write's
// real duration.
const apiPendingStaleAfter = 10 * time.Minute

// apiIdemOutcome reports what reserveAPIIdempotencyKey decided. When acquired
// is false the response is already written and the caller must not run the
// write; status/replayed feed the audit log. stamp is the Unix-second
// reservation timestamp fencing the owner's complete/release operations
// against a stale-reclaiming successor: only the current owner of the row may
// fill or delete it.
type apiIdemOutcome struct {
	acquired bool
	status   int
	replayed bool
	stamp    int64
}

// apiWrite wraps a mutating JSON endpoint with Idempotency-Key replay and the
// API audit trail. The key scopes to the token; replaying a key with a
// different method/URL/body is a 422 so a client cannot mistake one operation
// for another. The reservation row is inserted BEFORE the write executes, so
// the primary key itself is the atomic claim: two concurrent retries cannot
// both pass a check-then-insert and duplicate the side effect.
func (s *Server) apiWrite(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if key == "" || apiDryRun(r) {
			aw := &apiStatusWriter{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(aw, r)
			s.logAPIWrite(r, aw.status, false)
			return
		}
		if len(key) > 255 {
			writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "Idempotency-Key is too long", map[string]string{"idempotency_key": "maximum length is 255 characters"}, "Use a unique key of at most 255 characters.")
			s.logAPIWrite(r, http.StatusUnprocessableEntity, false)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, apiMaxJSONBody)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			status := http.StatusBadRequest
			message := "could not read request body"
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				status = http.StatusRequestEntityTooLarge
				message = "request body is too large"
			}
			writeAPIError(w, r, status, "validation_failed", message, nil, fmt.Sprintf("Keep idempotent JSON requests under %d bytes.", apiMaxJSONBody))
			s.logAPIWrite(r, status, false)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		requestHash := fmt.Sprintf("%s %s %s", r.Method, r.URL.RequestURI(), sha256Hex(body))
		tok, _ := currentAPIToken(r)
		outcome := s.reserveAPIIdempotencyKey(w, r, tok, key, requestHash)
		if !outcome.acquired {
			s.logAPIWrite(r, outcome.status, outcome.replayed)
			return
		}

		settled := false
		defer func() {
			if !settled {
				// Release the pending reservation if the handler panics or
				// exits without completing so retries are not wedged for 10m.
				s.releaseAPIIdempotencyKey(r.Context(), tok.ID, key, outcome.stamp)
			}
		}()

		capture := &apiCaptureWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(capture, r)
		status := capture.status
		responseBody := capture.body.Bytes()
		if status < 500 {
			s.finalizeAPIIdempotencyKey(r.Context(), tok, key, outcome.stamp, status, responseBody, w.Header())
			settled = true
		}
		w.WriteHeader(status)
		_, _ = w.Write(responseBody)
		s.logAPIWrite(r, status, false)
	}
}

// reserveAPIIdempotencyKey atomically claims (token, key) with a pending row.
// When the row already exists the outcome depends on the stored record: an
// expired completed row or an orphaned pending row is atomically reclaimed, a
// matching live completed row replays its stored response (headers included —
// the original ETag must survive a replay so the client can chain If-Match),
// a different request hash is a 422, and a live pending sibling is a 409.
func (s *Server) reserveAPIIdempotencyKey(w http.ResponseWriter, r *http.Request, tok query.ApiToken, key, requestHash string) apiIdemOutcome {
	ctx := r.Context()
	now := time.Now().Unix()
	err := s.Q.ReserveAPIIdempotencyKey(ctx, query.ReserveAPIIdempotencyKeyParams{
		TokenID: tok.ID, Key: key, RequestHash: requestHash, CreatedAt: now,
	})
	if err == nil {
		return apiIdemOutcome{acquired: true, stamp: now}
	}
	if !isAPIUniqueViolation(err) {
		s.apiInternalError(w, r, "reserve idempotency key", err)
		return apiIdemOutcome{status: http.StatusInternalServerError}
	}

	inProgress := func() apiIdemOutcome {
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, r, http.StatusConflict, "idempotency_in_progress",
			"another request with this Idempotency-Key is being processed", nil,
			"Retry after the number of seconds in Retry-After; the response will then replay the stored result.")
		return apiIdemOutcome{status: http.StatusConflict}
	}

	stored, err := s.Q.GetAPIIdempotencyKey(ctx, query.GetAPIIdempotencyKeyParams{TokenID: tok.ID, Key: key})
	if errors.Is(err, sql.ErrNoRows) {
		// The conflicting row vanished between insert and select (expiry
		// cleanup or a 5xx release); retrying the claim is the honest answer.
		return inProgress()
	}
	if err != nil {
		s.apiInternalError(w, r, "lookup idempotency key", err)
		return apiIdemOutcome{status: http.StatusInternalServerError}
	}

	staleBefore := now - int64(apiPendingStaleAfter/time.Second)
	expiredBefore := now - int64(apiIdempotencyTTL/time.Second)
	reclaim := func() apiIdemOutcome {
		// One conditional UPDATE instead of delete-then-insert so two
		// concurrent callers cannot both reclaim and double-execute.
		reclaimed, err := s.Q.ReclaimAPIIdempotencyKey(ctx, query.ReclaimAPIIdempotencyKeyParams{
			NowUnix: now, RequestHash: requestHash, TokenID: tok.ID, Key: key,
			StaleBefore: staleBefore, ExpiredBefore: expiredBefore,
		})
		if err != nil {
			s.apiInternalError(w, r, "reclaim idempotency key", err)
			return apiIdemOutcome{status: http.StatusInternalServerError}
		}
		if reclaimed == 1 {
			return apiIdemOutcome{acquired: true, stamp: now}
		}
		return inProgress()
	}

	// Expired completed keys (>24h) and orphaned pending reservations (>10m)
	// are reclaimed before comparing request_hash, so neither blocks reuse of
	// the key for a new payload after its window has elapsed.
	if (stored.Status != 0 && stored.CreatedAt < expiredBefore) || (stored.Status == 0 && stored.CreatedAt < staleBefore) {
		return reclaim()
	}
	if stored.RequestHash != requestHash {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "idempotency_mismatch",
			"Idempotency-Key was already used with a different request", nil,
			"Use a new Idempotency-Key for a different request, or resend byte-for-byte the original request.")
		return apiIdemOutcome{status: http.StatusUnprocessableEntity}
	}
	if stored.Status == 0 {
		return inProgress()
	}

	// Completed row: replay the stored response with its original headers.
	var storedHeaders map[string]string
	if json.Unmarshal([]byte(stored.ResponseHeaders), &storedHeaders) == nil {
		for name, value := range storedHeaders {
			if strings.EqualFold(name, "Content-Length") {
				continue
			}
			w.Header().Set(name, value)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Idempotency-Replayed", "true")
	w.WriteHeader(int(stored.Status))
	_, _ = w.Write([]byte(stored.Response))
	return apiIdemOutcome{status: int(stored.Status), replayed: true}
}

// releaseAPIIdempotencyKey removes an unsettled pending reservation. It
// detaches from request cancellation so a client disconnect cannot leave the
// key wedged as in-progress until apiPendingStaleAfter.
func (s *Server) releaseAPIIdempotencyKey(ctx context.Context, tokenID int64, key string, stamp int64) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.Q.DeleteAPIIdempotencyKey(cleanupCtx, query.DeleteAPIIdempotencyKeyParams{
		TokenID: tokenID, Key: key, CreatedAt: stamp,
	}); err != nil {
		s.Log.Warn("release failed idempotency reservation", "error", err)
	}
}

// finalizeAPIIdempotencyKey lazily prunes expired keys and records the final
// response on the pending reservation. It detaches from request cancellation so
// a client disconnecting right after a committed write still gets a replayable
// record rather than a 10-minute in-progress wedge.
func (s *Server) finalizeAPIIdempotencyKey(ctx context.Context, tok query.ApiToken, key string, stamp int64, status int, body []byte, header http.Header) {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = s.Q.DeleteExpiredAPIIdempotencyKeys(saveCtx, time.Now().Add(-apiIdempotencyTTL).Unix())

	stored := map[string]string{}
	for name, values := range header {
		if len(values) > 0 && !strings.EqualFold(name, "Content-Length") {
			stored[http.CanonicalHeaderKey(name)] = values[0]
		}
	}
	headerJSON, err := json.Marshal(stored)
	if err != nil {
		headerJSON = []byte("{}")
	}
	affected, err := s.Q.CompleteAPIIdempotencyKey(saveCtx, query.CompleteAPIIdempotencyKeyParams{
		Status: int64(status), Response: string(body), ResponseHeaders: string(headerJSON),
		TokenID: tok.ID, Key: key, CreatedAt: stamp,
	})
	if err != nil {
		s.Log.Warn("complete idempotency key", "error", err)
		return
	}
	if affected == 0 {
		// The reservation was reclaimed by a newer request while this one was
		// still running (a >10-minute write). The write itself already happened
		// and its response goes to this caller; only replay is lost.
		s.Log.Warn("idempotency reservation lost to a stale reclaim; response not replayable", "key", key)
	}
}

func isAPIUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// logAPIWrite is the write-request audit hook required by the API design.
// The action carries the token name (api:<name>); the description carries the
// exact method/path/status so validation failures are auditable too.
func (s *Server) logAPIWrite(r *http.Request, status int, replayed bool) {
	tok, ok := currentAPIToken(r)
	if !ok {
		return
	}
	name := activity.NormalizeToken(tok.Name)
	if runes := []rune(name); len(runes) > 48 {
		name = string(runes[:48])
	}
	level := "info"
	if status >= 500 {
		level = "error"
	} else if status >= 400 {
		level = "warn"
	}
	target := "api"
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) >= 3 && parts[0] == "api" && parts[1] == "v1" {
		target = parts[2]
	}
	description := fmt.Sprintf("method=%s path=%s status=%d token_id=%d", r.Method, activity.Quote(r.URL.RequestURI()), status, tok.ID)
	if replayed {
		description += " idempotency_replayed=true"
	}
	activity.Log(r.Context(), s.DB, level, "api:"+name, target, description)
}

func apiDryRun(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("dry_run"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// apiTime renders timestamps in UTC RFC3339. Inputs without an explicit zone
// are parsed in the site time zone (parseAPITime).
func apiTime(unix int64) string {
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}

func apiTimePtr(unix sql.NullInt64) any {
	if !unix.Valid {
		return nil
	}
	return apiTime(unix.Int64)
}

// parseAPITime accepts RFC3339 first; when no zone is present it interprets
// the value in the configured site time zone.
func parseAPITime(value, tzName string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, errors.New("time can't be blank")
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t, nil
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		loc = time.UTC
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, value, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time %q", value)
}

// apiETag is a strong ETag derived from lock_version. Unlike the previous
// updated_at-second tag, lock_version changes on every write, so two fast
// consecutive writes can never share a tag.
func apiETag(lockVersion int64) string {
	return `"` + strconv.FormatInt(lockVersion, 10) + `"`
}

func setAPIETag(w http.ResponseWriter, lockVersion int64) {
	w.Header().Set("ETag", apiETag(lockVersion))
}

// parseAPIIfMatchVersion extracts the version the client claims from its
// If-Match header. It returns nil when there is nothing to enforce (no
// header, or '*'); ok is false when a supplied value cannot be parsed as a
// version, which callers treat as a mismatch. The version is threaded into
// the conditional UPDATE/DELETE, which makes the check atomic with the write
// — the window where a pre-check passes and a concurrent writer then
// overwrites cannot exist. Comma-separated lists use the first entry; agents
// send a single ETag in practice.
func parseAPIIfMatchVersion(r *http.Request) (version *int64, ok bool) {
	header := strings.TrimSpace(r.Header.Get("If-Match"))
	if header == "" {
		return nil, true
	}
	part := strings.TrimSpace(strings.SplitN(header, ",", 2)[0])
	if part == "*" {
		return nil, true
	}
	part = strings.TrimPrefix(part, "W/")
	part = strings.Trim(part, `"`)
	n, err := strconv.ParseInt(part, 10, 64)
	if err != nil || n < 0 {
		return nil, false
	}
	return &n, true
}

// writeAPIConflict is the 409 shape shared by If-Match mismatches and
// optimistic-locking losses.
func writeAPIConflict(w http.ResponseWriter, r *http.Request) {
	writeAPIError(w, r, http.StatusConflict, "conflict",
		"the resource changed since the ETag you sent", nil,
		"GET the current resource, merge your changes, then retry with its current ETag in If-Match.")
}

// apiIfMatchVersion parses If-Match for a write handler, answering 409 itself
// when the header is malformed. nil means no version enforcement.
func apiIfMatchVersion(w http.ResponseWriter, r *http.Request) (*int64, bool) {
	version, ok := parseAPIIfMatchVersion(r)
	if !ok {
		writeAPIConflict(w, r)
		return nil, false
	}
	return version, true
}

// checkAPIDryRunVersion enforces If-Match during a dry run (where no SQL UPDATE
// runs to check lock_version). Returns false after writing 409 conflict.
func checkAPIDryRunVersion(w http.ResponseWriter, r *http.Request, ifMatchVersion *int64, currentVersion int64) bool {
	if ifMatchVersion != nil && *ifMatchVersion != currentVersion {
		writeAPIConflict(w, r)
		return false
	}
	return true
}

func apiIDParam(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return id, err == nil && id > 0
}

func itoa64(v int64) string {
	return strconv.FormatInt(v, 10)
}

func writeAPINotFound(w http.ResponseWriter, r *http.Request, resource string) {
	writeAPIError(w, r, http.StatusNotFound, "not_found", resource+" was not found", nil, "Check the id/slug, or list the collection endpoint to discover current resources.")
}

func apiLimitOffset(w http.ResponseWriter, r *http.Request) (limit int64, offset int64, ok bool) {
	limit = 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 1 || n > 100 {
			writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "limit must be an integer between 1 and 100", map[string]string{"limit": "must be between 1 and 100"}, "Use limit=50 or another value from 1 to 100.")
			return 0, 0, false
		}
		limit = n
	}
	rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	if rawCursor == "" {
		return limit, 0, true
	}
	decoded, err := base64.RawURLEncoding.DecodeString(rawCursor)
	if err != nil || !strings.HasPrefix(string(decoded), "o") {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "cursor is invalid", map[string]string{"cursor": "invalid cursor"}, "Use the next_cursor value returned by the previous list response without modifying it.")
		return 0, 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(string(decoded), "o"), 10, 64)
	if err != nil || n < 0 {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "cursor is invalid", map[string]string{"cursor": "invalid cursor"}, "Use the next_cursor value returned by the previous list response without modifying it.")
		return 0, 0, false
	}
	return limit, n, true
}

func encodeAPICursor(offset int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o" + strconv.FormatInt(offset, 10)))
}

func apiNextCursor(offset, limit, total int64) string {
	if offset >= total || limit >= total-offset {
		return ""
	}
	return encodeAPICursor(offset + limit)
}

// apiSiteBaseURL returns the configured canonical site URL. During local
// development a missing/invalid setting falls back to the request host so
// absolute_url fields are still usable.
func (s *Server) apiSiteBaseURL(ctx context.Context, r *http.Request) string {
	if st, err := s.Settings().Get(ctx); err == nil && st.Url.Valid {
		if u, err := url.Parse(strings.TrimSpace(st.Url.String)); err == nil && u.Scheme != "" && u.Host != "" {
			return strings.TrimRight(u.Scheme+"://"+u.Host, "/")
		}
	}
	scheme := "http"
	if r != nil && r.TLS != nil {
		scheme = "https"
	}
	if r != nil && r.Host != "" {
		return scheme + "://" + r.Host
	}
	return ""
}

func (s *Server) apiArticleURL(ctx context.Context, r *http.Request, slug string) string {
	base := s.apiSiteBaseURL(ctx, r)
	return base + comments.ArticlePath(s.routePrefix(ctx), slug)
}

func apiString(v sql.NullString) string {
	if !v.Valid {
		return ""
	}
	return v.String
}

// filterAPIFields implements fields=a,b,c for top-level object keys. id is
// always retained so sparse responses remain actionable.
func filterAPIFields(obj map[string]any, raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return obj
	}
	out := map[string]any{}
	if id, ok := obj["id"]; ok {
		out["id"] = id
	}
	for _, field := range strings.Split(raw, ",") {
		field = strings.TrimSpace(field)
		if value, ok := obj[field]; ok && field != "id" {
			out[field] = value
		}
	}
	return out
}

func parseAPIIncludes(raw string) map[string]bool {
	out := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out[part] = true
		}
	}
	return out
}

// apiJobPayloadAllowlist are the payload keys the API may expose. Import
// payloads carry feed URLs with embedded credentials and server-local paths,
// which is also why the jobs endpoints filter to the article-centric kinds in
// SQL: even with this allowlist, unrelated kinds stay invisible.
var apiJobPayloadAllowlist = map[string]bool{
	"article_id":   true,
	"platform":     true,
	"requested_at": true,
}

// apiJobMap is the public representation of one job_runs row. The payload is
// reduced to the allowlisted operational keys; last_error is kept because the
// whitelisted kinds only ever carry database errors or third-party platform
// responses, never credentials.
func apiJobMap(job query.JobRun) map[string]any {
	var payload any
	if job.Payload.Valid {
		var raw map[string]any
		if err := json.Unmarshal([]byte(job.Payload.String), &raw); err == nil {
			filtered := map[string]any{}
			for key, value := range raw {
				if apiJobPayloadAllowlist[key] {
					filtered[key] = value
				}
			}
			payload = filtered
		}
	}
	return map[string]any{
		"id":         job.ID,
		"kind":       job.Kind,
		"payload":    payload,
		"run_at":     apiTime(job.RunAt),
		"status":     job.Status,
		"attempts":   job.Attempts,
		"last_error": apiString(job.LastError),
		"created_at": apiTime(job.CreatedAt),
		"updated_at": apiTime(job.UpdatedAt),
	}
}

// apiJobKinds lists the job kinds visible through the API. It must match the
// kind filter baked into the ListAPIJobRuns queries; apiJobShow uses it to
// answer 404 for jobs outside the API surface.
var apiJobKinds = map[string]bool{
	"publish_article":       true,
	"send_newsletter":       true,
	"crosspost":             true,
	"fetch_social_comments": true,
}

func (s *Server) apiJobsForArticleAfter(ctx context.Context, afterID, articleID int64) ([]map[string]any, error) {
	rows, err := s.Q.ListJobRunsForArticleAfter(ctx, query.ListJobRunsForArticleAfterParams{AfterID: afterID, ArticleID: articleID})
	if err != nil {
		return nil, err
	}
	jobs := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		jobs = append(jobs, apiJobMap(row))
	}
	return jobs, nil
}

func (s *Server) apiJobHighWater(ctx context.Context) (int64, error) {
	id, err := s.Q.GetLatestJobRunID(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}
