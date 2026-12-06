package httpd

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"rables/internal/db/query"
	"rables/internal/domain"
	tagsvc "rables/internal/service/tags"
)

type apiTagInput struct {
	Name *string `json:"name"`
}

func apiTagMap(tag query.Tag) map[string]any {
	return map[string]any{
		"id":         tag.ID,
		"name":       tag.Name,
		"slug":       tag.Slug,
		"created_at": apiTime(tag.CreatedAt),
		"updated_at": apiTime(tag.UpdatedAt),
	}
}

// apiTagsList implements GET /api/v1/tags. The count is published articles
// only, matching the agent-facing contract rather than the admin's all-status
// count.
func (s *Server) apiTagsList(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Q.ListTagsWithPublishedArticleCount(r.Context())
	if err != nil {
		s.apiInternalError(w, r, "api list tags", err)
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		obj := apiTagMap(query.Tag{ID: row.ID, Name: row.Name, Slug: row.Slug, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt})
		obj["published_articles_total"] = row.PublishedArticlesTotal
		data = append(data, filterAPIFields(obj, r.URL.Query().Get("fields")))
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"data": data, "total": len(data)})
}

func (s *Server) apiTagCreate(w http.ResponseWriter, r *http.Request) {
	var input apiTagInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	if input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "tag name is required", map[string]string{"name": "can't be blank"}, "Send {\"name\":\"go\"}.")
		return
	}
	name := strings.TrimSpace(*input.Name)
	if apiDryRun(r) {
		if clash, err := s.Q.GetTagByLowerName(r.Context(), name); err == nil {
			writeAPIError(w, r, http.StatusUnprocessableEntity, "conflict", "tag name has already been taken", map[string]string{"name": "has already been taken"}, "Use PATCH /api/v1/tags/"+itoa64(clash.ID)+" to rename it, or choose another name.")
			return
		} else if !errors.Is(err, sql.ErrNoRows) {
			s.apiInternalError(w, r, "api dry-run tag lookup", err)
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "create", "name": name}, "warnings": nil})
		return
	}
	tag, err := tagsvc.Create(r.Context(), s.Q, name)
	if err != nil {
		s.writeAPITagError(w, r, err)
		return
	}
	obj := apiTagMap(tag)
	setAPIETag(w, tag.LockVersion)
	writeAPIJSON(w, http.StatusCreated, obj)
}

func (s *Server) apiTagForWrite(w http.ResponseWriter, r *http.Request) (query.Tag, *int64, bool) {
	id, ok := apiIDParam(r, "id")
	if !ok {
		writeAPINotFound(w, r, "tag")
		return query.Tag{}, nil, false
	}
	tag, err := s.Q.GetTagByID(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeAPINotFound(w, r, "tag")
		return query.Tag{}, nil, false
	}
	if err != nil {
		s.apiInternalError(w, r, "api get tag", err)
		return query.Tag{}, nil, false
	}
	ifMatchVersion, ok := apiIfMatchVersion(w, r)
	if !ok {
		return query.Tag{}, nil, false
	}
	return tag, ifMatchVersion, true
}

func (s *Server) apiTagUpdate(w http.ResponseWriter, r *http.Request) {
	tag, ifMatchVersion, ok := s.apiTagForWrite(w, r)
	if !ok {
		return
	}
	var input apiTagInput
	if !decodeAPIJSON(w, r, &input, false) {
		return
	}
	if input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", "tag name is required", map[string]string{"name": "can't be blank"}, "PATCH accepts {\"name\":\"new name\"}; the slug is intentionally unchanged.")
		return
	}
	name := strings.TrimSpace(*input.Name)
	if apiDryRun(r) {
		if !checkAPIDryRunVersion(w, r, ifMatchVersion, tag.LockVersion) {
			return
		}
		if clash, err := s.Q.GetTagByLowerName(r.Context(), name); err == nil && clash.ID != tag.ID {
			s.writeAPITagError(w, r, tagsvc.ErrNameTaken)
			return
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.apiInternalError(w, r, "api dry-run tag lookup", err)
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "rename", "id": tag.ID, "from": tag.Name, "to": name}, "warnings": []string{"renaming a tag bumps tagged articles' updated_at cache keys; the slug does not change"}})
		return
	}
	if err := tagsvc.Rename(r.Context(), s.DB, tag.ID, name, ifMatchVersion); err != nil {
		s.writeAPITagError(w, r, err)
		return
	}
	updated, err := s.Q.GetTagByID(r.Context(), tag.ID)
	if err != nil {
		s.apiInternalError(w, r, "api reload tag", err)
		return
	}
	setAPIETag(w, updated.LockVersion)
	writeAPIJSON(w, http.StatusOK, apiTagMap(updated))
}

func (s *Server) apiTagDelete(w http.ResponseWriter, r *http.Request) {
	tag, ifMatchVersion, ok := s.apiTagForWrite(w, r)
	if !ok {
		return
	}
	if apiDryRun(r) {
		if !checkAPIDryRunVersion(w, r, ifMatchVersion, tag.LockVersion) {
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"would": map[string]any{"action": "delete", "id": tag.ID, "name": tag.Name}, "warnings": []string{"articles keep their content, but this tag is removed from them and subscribers"}})
		return
	}
	if err := tagsvc.Destroy(r.Context(), s.DB, tag.ID, ifMatchVersion); err != nil {
		s.writeAPITagError(w, r, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": tag.ID, "name": tag.Name})
}

func (s *Server) writeAPITagError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeAPINotFound(w, r, "tag")
	case errors.Is(err, domain.ErrLockConflict):
		writeAPIConflict(w, r)
	case errors.Is(err, tagsvc.ErrNameBlank):
		writeAPIError(w, r, http.StatusUnprocessableEntity, "validation_failed", err.Error(), map[string]string{"name": "can't be blank"}, "Send a non-empty tag name.")
	case errors.Is(err, tagsvc.ErrNameTaken):
		writeAPIError(w, r, http.StatusUnprocessableEntity, "conflict", err.Error(), map[string]string{"name": "has already been taken"}, "Tag names are unique case-insensitively; choose another name or use the existing tag.")
	default:
		s.apiInternalError(w, r, "api write tag", err)
	}
}
