package httpd

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"rables/internal/db/query"
	"rables/internal/service/activity"
	"rables/internal/templates"
)

// RegisterAPITokenAdminRoutes mounts the token management UI. Tokens are
// created here rather than through the API itself so a leaked write/full token
// cannot mint additional credentials.
func RegisterAPITokenAdminRoutes(r chi.Router, s *Server) {
	r.Route("/admin/api_tokens", func(r chi.Router) {
		r.Use(s.RequireAuth)
		r.Get("/", s.adminAPITokensIndex)
		r.Post("/", s.adminAPITokensCreate)
		r.Post("/{id}/revoke", s.adminAPITokensRevoke)
	})
}

type adminAPITokenRow struct {
	ID          int64
	Name        string
	Prefix      string
	Scope       string
	LastUsed    string
	Expires     string
	Created     string
	Revoked     bool
	RevokedText string
}

type adminAPITokensData struct {
	Flash        templates.Flash
	Tokens       []adminAPITokenRow
	CreatedToken string
	CreatedName  string
	Error        string
	Name         string
	Scope        string
	ExpiresAt    string
}

func (s *Server) adminAPITokensIndex(w http.ResponseWriter, r *http.Request) {
	s.renderAPITokens(w, r, adminAPITokensData{Flash: s.PopFlash(r, w), Scope: apiScopeRead}, http.StatusOK)
}

func (s *Server) renderAPITokens(w http.ResponseWriter, r *http.Request, data adminAPITokensData, status int) {
	rows, err := s.Q.ListAPITokens(r.Context())
	if err != nil {
		s.Log.Error("list api tokens", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	data.Tokens = make([]adminAPITokenRow, 0, len(rows))
	for _, tok := range rows {
		row := adminAPITokenRow{ID: tok.ID, Name: tok.Name, Prefix: tok.TokenPrefix, Scope: tok.Scope, Revoked: tok.RevokedAt.Valid}
		if tok.LastUsedAt.Valid {
			row.LastUsed = apiTime(tok.LastUsedAt.Int64)
		}
		if tok.ExpiresAt.Valid {
			row.Expires = apiTime(tok.ExpiresAt.Int64)
		}
		if tok.RevokedAt.Valid {
			row.RevokedText = apiTime(tok.RevokedAt.Int64)
		}
		row.Created = apiTime(tok.CreatedAt)
		data.Tokens = append(data.Tokens, row)
	}
	s.render(w, status, "admin_api_tokens", data)
}

func newAPITokenPlaintext() (plain, prefix, hash string, err error) {
	buf := make([]byte, 32)
	if _, err = rand.Read(buf); err != nil {
		return "", "", "", err
	}
	plain = "rbl_" + hex.EncodeToString(buf)
	prefix = plain[:len("rbl_")+8]
	hash = sha256Hex([]byte(plain))
	return plain, prefix, hash, nil
}

func (s *Server) adminAPITokensCreate(w http.ResponseWriter, r *http.Request) {
	if !parseCappedForm(w, r) {
		return
	}
	user, _ := CurrentUser(r)
	name := strings.TrimSpace(r.FormValue("name"))
	scope := r.FormValue("scope")
	expiresRaw := strings.TrimSpace(r.FormValue("expires_at"))
	data := adminAPITokensData{Name: name, Scope: scope, ExpiresAt: expiresRaw}
	if scope == "" {
		scope = apiScopeRead
		data.Scope = scope
	}
	if name == "" {
		data.Error = "Name can't be blank."
		s.renderAPITokens(w, r, data, http.StatusUnprocessableEntity)
		return
	}
	if apiScopeRank(scope) == 0 {
		data.Error = "Scope is invalid."
		s.renderAPITokens(w, r, data, http.StatusUnprocessableEntity)
		return
	}
	var expires sql.NullInt64
	if expiresRaw != "" {
		st, err := s.Settings().Get(r.Context())
		if err != nil {
			s.Log.Error("load settings", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		t, err := parseAPITime(expiresRaw, st.TimeZone)
		if err != nil {
			data.Error = "Expiration time is invalid."
			s.renderAPITokens(w, r, data, http.StatusUnprocessableEntity)
			return
		}
		expires = sql.NullInt64{Int64: t.Unix(), Valid: true}
	}
	plain, prefix, hash, err := newAPITokenPlaintext()
	if err != nil {
		s.Log.Error("generate api token", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	now := time.Now().Unix()
	tok, err := s.Q.CreateAPIToken(r.Context(), query.CreateAPITokenParams{
		UserID: user.ID, Name: name, TokenPrefix: prefix, TokenHash: hash, Scope: scope,
		ExpiresAt: expires, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		s.Log.Error("create api token", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	activity.Log(r.Context(), s.DB, "info", "created", "api_token", fmt.Sprintf("name=%s scope=%s", activity.Quote(tok.Name), activity.Quote(tok.Scope)))
	data.CreatedToken = plain
	data.CreatedName = tok.Name
	data.Name, data.Scope, data.ExpiresAt = "", apiScopeRead, ""
	s.renderAPITokens(w, r, data, http.StatusCreated)
}

func (s *Server) adminAPITokensRevoke(w http.ResponseWriter, r *http.Request) {
	id, ok := apiIDParam(r, "id")
	if !ok {
		http.NotFound(w, r)
		return
	}
	now := time.Now().Unix()
	n, err := s.Q.RevokeAPIToken(r.Context(), query.RevokeAPITokenParams{RevokedAt: sql.NullInt64{Int64: now, Valid: true}, UpdatedAt: now, ID: id})
	if err != nil {
		s.Log.Error("revoke api token", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if n == 0 {
		s.SetFlash(w, templates.Flash{Alert: "API token was already revoked or does not exist."})
	} else {
		activity.Log(r.Context(), s.DB, "info", "revoked", "api_token", fmt.Sprintf("id=%d", id))
		s.SetFlash(w, templates.Flash{Notice: "API token was revoked."})
	}
	http.Redirect(w, r, "/admin/api_tokens", http.StatusSeeOther)
}
