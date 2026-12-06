package httpd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"rables/internal/db/query"
	"rables/internal/ssrf"
)

// apiRemoteLookup is indirected for tests, which use loopback httptest
// servers that the production SSRF guard correctly refuses.
var apiRemoteLookup = ssrf.LookupIP

const maxAPIRemoteMediaBytes = 20 << 20

func apiMediaMap(file query.File, baseURL string) map[string]any {
	url := "/files/" + file.Key
	alt := strings.TrimSuffix(file.Filename, path.Ext(file.Filename))
	alt = strings.NewReplacer("[", "\\[", "]", "\\]", "\n", " ").Replace(alt)
	return map[string]any{
		"key":          file.Key,
		"filename":     file.Filename,
		"url":          url,
		"absolute_url": baseURL + url,
		"content_type": apiString(file.ContentType),
		"byte_size":    file.ByteSize,
		"created_at":   apiTime(file.CreatedAt),
		"markdown":     fmt.Sprintf("![%s](%s)", alt, url),
	}
}

// apiMediaList lists recently uploaded originals; image variants stay hidden
// because agents embed the original /files/<key> URL.
func (s *Server) apiMediaList(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := apiLimitOffset(w, r)
	if !ok {
		return
	}
	rows, err := s.Q.ListRecentOriginalFiles(r.Context(), query.ListRecentOriginalFilesParams{Limit: limit, Offset: offset})
	if err != nil {
		s.apiInternalError(w, r, "api list media", err)
		return
	}
	total, err := s.Q.CountOriginalFiles(r.Context())
	if err != nil {
		s.apiInternalError(w, r, "api count media", err)
		return
	}
	base := s.apiSiteBaseURL(r.Context(), r)
	data := make([]map[string]any, 0, len(rows))
	for _, file := range rows {
		data = append(data, filterAPIFields(apiMediaMap(file, base), r.URL.Query().Get("fields")))
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": apiNextCursor(offset, limit, total), "total": total})
}

// apiMediaUpload accepts multipart/form-data with a file part, mirroring the
// admin uploader but returning the agent-ready Markdown form.
func (s *Server) apiMediaUpload(w http.ResponseWriter, r *http.Request) {
	s.clearRequestDeadlines(w)
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadSize)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeAPIError(w, r, http.StatusRequestEntityTooLarge, "validation_failed", "file is too large", map[string]string{"file": "maximum size is 100MB"}, "Compress or resize the file and retry.")
		} else {
			writeAPIError(w, r, http.StatusBadRequest, "validation_failed", "multipart form is malformed", nil, "Send multipart/form-data with one file part named file.")
		}
		return
	}
	defer r.MultipartForm.RemoveAll()
	src, header, err := r.FormFile("file")
	if err != nil {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "missing file", map[string]string{"file": "can't be blank"}, "Send multipart/form-data with a file part named file.")
		return
	}
	defer src.Close()
	// Store reads the upload into memory as well, so buffering here does not
	// raise the memory ceiling; it does let Idempotency-Key use the semantic
	// file contents rather than the multipart boundary (which clients often
	// randomize on every retry).
	data, err := io.ReadAll(src)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeAPIError(w, r, http.StatusRequestEntityTooLarge, "validation_failed", "file is too large", map[string]string{"file": "maximum size is 100MB"}, "Compress or resize the file and retry.")
		} else {
			writeAPIError(w, r, http.StatusBadRequest, "validation_failed", "could not read uploaded file", map[string]string{"file": "could not be read"}, "Retry the upload; if it repeats, check the file size and multipart encoding.")
		}
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var tok query.ApiToken
	var stamp int64
	reserved := false
	if key != "" {
		if len(key) > 255 {
			writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "Idempotency-Key is too long", map[string]string{"idempotency_key": "maximum length is 255 characters"}, "Use a unique key of at most 255 characters.")
			return
		}
		requestHash := fmt.Sprintf("%s %s multipart:%s filename:%s content_type:%s", r.Method, r.URL.RequestURI(), sha256Hex(data), header.Filename, header.Header.Get("Content-Type"))
		tok, _ = currentAPIToken(r)
		// Same atomic reservation as apiWrite: the write must not execute twice
		// when two retries race.
		outcome := s.reserveAPIIdempotencyKey(w, r, tok, key, requestHash)
		if !outcome.acquired {
			return
		}
		reserved, stamp = true, outcome.stamp
	}
	settled := !reserved
	defer func() {
		if !settled {
			s.releaseAPIIdempotencyKey(r.Context(), tok.ID, key, stamp)
		}
	}()
	file, err := s.Media().Store(r.Context(), bytes.NewReader(data), header.Filename, header.Header.Get("Content-Type"))
	if err != nil {
		s.apiInternalError(w, r, "api store media upload", err)
		return
	}
	obj := apiMediaMap(file, s.apiSiteBaseURL(r.Context(), r))
	if key == "" {
		writeAPIJSON(w, http.StatusCreated, obj)
		return
	}
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(obj)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	s.finalizeAPIIdempotencyKey(r.Context(), tok, key, stamp, http.StatusCreated, buf.Bytes(), w.Header())
	settled = true
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(buf.Bytes())
}

type apiMediaFromURLInput struct {
	URL      string `json:"url"`
	Filename string `json:"filename"`
}

// apiMediaFromURL fetches a remote file through the same SSRF rules as feed
// imports. Every redirect target is checked again so a public URL cannot bounce
// the server into the private network.
func (s *Server) apiMediaFromURL(w http.ResponseWriter, r *http.Request) {
	var input apiMediaFromURLInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	rawurl := strings.TrimSpace(input.URL)
	if rawurl == "" || !ssrf.SafeRemoteURL(r.Context(), rawurl, apiRemoteLookup) {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "url is not a safe remote http(s) URL", map[string]string{"url": "must be public http(s) and not resolve to a private/reserved address"}, "Use a direct public file URL. Redirect targets are checked too.")
		return
	}
	filename := strings.TrimSpace(input.Filename)
	if filename == "" {
		if u, err := url.Parse(rawurl); err == nil {
			filename = path.Base(u.Path)
		}
	}
	filename = path.Base(strings.ReplaceAll(filename, "\\", "/"))
	if filename == "." || filename == "/" || filename == "" {
		filename = "download"
	}
	if apiDryRun(r) {
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "fetch_media", "url": rawurl, "filename": filename}, "warnings": []string{"the remote server is contacted only in the real request; redirects are re-validated against the SSRF rules"}})
		return
	}
	body, contentType, err := fetchAPIRemoteMedia(r, rawurl)
	if err != nil {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "could not fetch remote media: "+err.Error(), map[string]string{"url": "fetch failed"}, "Check that the URL is public, returns 200 and is under 20MB.")
		return
	}
	file, err := s.Media().Store(r.Context(), bytes.NewReader(body), filename, contentType)
	if err != nil {
		s.apiInternalError(w, r, "api store remote media", err)
		return
	}
	writeAPIJSON(w, http.StatusCreated, apiMediaMap(file, s.apiSiteBaseURL(r.Context(), r)))
}

func apiMediaHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if !ssrf.SafeRemoteURL(req.Context(), req.URL.String(), apiRemoteLookup) {
				return fmt.Errorf("redirect to unsafe URL blocked")
			}
			return nil
		},
	}
}

func fetchAPIRemoteMedia(r *http.Request, rawurl string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := apiMediaHTTPClient().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIRemoteMediaBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxAPIRemoteMediaBytes {
		return nil, "", fmt.Errorf("file exceeds the 20MB remote media limit")
	}
	contentType := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	return body, contentType, nil
}
