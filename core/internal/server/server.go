// Package server wires the HTTP API and the embedded web UI of the core.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

// CookieName is the session cookie. The __Host- prefix makes the browser
// insist on Secure, Path=/ and no Domain.
const CookieName = "__Host-alterme_session"

const maxBody = 64 << 10

// Config holds what the handler needs.
type Config struct {
	Version   string
	StartedAt time.Time
	Web       fs.FS // the built web UI; nil or without index.html serves a notice
	Auth      *auth.Service
	Limiter   *auth.Limiter
	Logger    *slog.Logger
	// Components reports the system components; nil shows none.
	Components Components
	// Catalog provides module manifests; nil shows an empty catalog.
	Catalog Catalog
	// Instances manages module instances; nil disables module operations.
	Instances Instances
	// DeadLetters manages JetStream dead letters; nil disables DLQ operations.
	DeadLetters DeadLetters
	// Snapshots manages encrypted installation snapshots; nil disables snapshots.
	Snapshots Snapshots
	// Installation manages installation-wide settings; nil disables them.
	Installation Installation
	// UIPort is the public HTTPS port of the UI proxy (:8444 by default); 0 disables the link.
	UIPort int
}

// Components is the supervisor of the system components as the API sees it.
type Components interface {
	Statuses() []system.Status
	Events(ctx context.Context, limit int, before int64) ([]store.ComponentEvent, error)
}

type handler struct {
	Config
}

// New returns the root handler.
func New(cfg Config) http.Handler {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	h := &handler{Config: cfg}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", h.health)
	mux.HandleFunc("GET /api/session", h.session)
	mux.HandleFunc("POST /api/setup", h.setup)
	mux.HandleFunc("POST /api/login", h.login)
	mux.Handle("POST /api/logout", h.requireSession(h.logout))
	mux.Handle("POST /api/logout-all", h.requireSession(h.logoutAll))
	mux.Handle("POST /api/password", h.requireSession(h.password))
	mux.Handle("POST /api/snapshot-password", h.requireSession(h.snapshotPassword))
	mux.Handle("GET /api/core", h.requireSession(h.core))
	mux.Handle("GET /api/components", h.requireSession(h.components))
	mux.Handle("GET /api/components/events", h.requireSession(h.componentEvents))
	mux.Handle("GET /api/catalog", h.requireSession(h.catalogSnapshot))
	mux.Handle("POST /api/catalog/refresh", h.requireSession(h.catalogRefresh))
	mux.Handle("GET /api/catalog/{id}/{version}", h.requireSession(h.catalogVersion))
	mux.Handle("GET /api/instances", h.requireSession(h.instancesList))
	mux.Handle("POST /api/instances", h.requireSession(h.instancesInstall))
	mux.Handle("GET /api/instances/{name}", h.requireSession(h.instanceGet))
	mux.Handle("GET /api/instances/{name}/updates", h.requireSession(h.instanceUpdates))
	mux.Handle("POST /api/instances/{name}/update", h.requireSession(h.instanceUpdate))
	mux.Handle("GET /api/instances/{name}/backups", h.requireSession(h.instanceBackups))
	mux.Handle("POST /api/instances/{name}/rollback", h.requireSession(h.instanceRollback))
	mux.Handle("PUT /api/instances/{name}/config", h.requireSession(h.instanceConfig))
	mux.Handle("PUT /api/instances/{name}/secrets", h.requireSession(h.instanceSecrets))
	mux.Handle("PUT /api/instances/{name}/service-spheres", h.requireSession(h.instanceServiceSpheres))
	mux.Handle("POST /api/instances/{name}/start", h.requireSession(h.instanceStart))
	mux.Handle("POST /api/instances/{name}/stop", h.requireSession(h.instanceStop))
	mux.Handle("DELETE /api/instances/{name}", h.requireSession(h.instanceRemove))
	mux.Handle("GET /api/instances/{name}/logs", h.requireSession(h.instanceLogs))
	mux.Handle("GET /api/dead-letters", h.requireSession(h.deadLettersList))
	mux.Handle("POST /api/dead-letters/{seq}/retry", h.requireSession(h.deadLetterRetry))
	mux.Handle("DELETE /api/dead-letters/{seq}", h.requireSession(h.deadLetterDiscard))
	mux.Handle("GET /api/installation", h.requireSession(h.installationGet))
	mux.Handle("PUT /api/installation", h.requireSession(h.installationSet))
	mux.Handle("GET /api/snapshots", h.requireSession(h.snapshotsList))
	mux.Handle("POST /api/snapshots", h.requireSession(h.snapshotsCreate))
	mux.Handle("PUT /api/snapshots/settings", h.requireSession(h.snapshotsSettings))
	mux.Handle("GET /api/snapshots/{id}/download", h.requireSession(h.snapshotDownload))
	mux.Handle("DELETE /api/snapshots/{id}", h.requireSession(h.snapshotDelete))
	mux.Handle("/api/", h.requireSession(func(w http.ResponseWriter, _ *http.Request, _ session) {
		writeError(w, http.StatusNotFound, "not_found", "Нет такого метода.")
	}))
	// "/" without a method: "GET /" would conflict with the "/api/" catch-all.
	mux.Handle("/", static(cfg.Web))

	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusForbidden, "cross_origin", "Запрос с чужого сайта отклонён.")
	}))
	return securityHeaders(cop.Handler(mux))
}

// session is the signed-in account of a request.
type session struct {
	account auth.Account
	token   string
}

func (h *handler) requireSession(next func(http.ResponseWriter, *http.Request, session)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := sessionToken(r)
		acc, err := h.Auth.Authenticate(r.Context(), token)
		if errors.Is(err, auth.ErrNoSession) {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Нужно войти.")
			return
		}
		if err != nil {
			h.internal(w, r, err)
			return
		}
		next(w, r, session{account: acc, token: token})
	})
}

func (h *handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *handler) session(w http.ResponseWriter, r *http.Request) {
	owner, err := h.Auth.HasOwner(r.Context())
	if err != nil {
		h.internal(w, r, err)
		return
	}
	if !owner {
		writeJSON(w, http.StatusOK, map[string]string{"state": "setup"})
		return
	}
	acc, err := h.Auth.Authenticate(r.Context(), sessionToken(r))
	if errors.Is(err, auth.ErrNoSession) {
		writeJSON(w, http.StatusOK, map[string]string{"state": "login"})
		return
	}
	if err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": "ok", "account": acc})
}

func (h *handler) setup(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if h.limited(w, ip) {
		return
	}
	var body struct {
		Code             string `json:"code"`
		Login            string `json:"login"`
		Password         string `json:"password"`
		SnapshotPassword string `json:"snapshot_password"`
	}
	if !decode(w, r, &body) {
		return
	}
	acc, token, err := h.Auth.Setup(r.Context(), auth.SetupRequest{
		Code: body.Code, Login: body.Login, Password: body.Password,
		SnapshotPassword: body.SnapshotPassword, UserAgent: r.UserAgent(),
	})
	var ve *auth.ValidationError
	switch {
	case errors.Is(err, auth.ErrOwnerExists):
		writeError(w, http.StatusConflict, "owner_exists", "Владелец уже зарегистрирован.")
		return
	case errors.Is(err, auth.ErrBadCode):
		h.Limiter.Fail(ip)
		writeError(w, http.StatusForbidden, "bad_code", "Код не подходит. Новый код выдаёт команда setup-code.")
		return
	case errors.As(err, &ve):
		writeError(w, http.StatusBadRequest, ve.Code, ve.Message)
		return
	case err != nil:
		h.internal(w, r, err)
		return
	}
	h.Limiter.Succeed(ip)
	h.Logger.Info("owner registered", "login", acc.Login)
	h.setCookie(w, token)
	writeJSON(w, http.StatusCreated, map[string]any{"account": acc})
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if h.limited(w, ip) {
		return
	}
	var body struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	acc, token, err := h.Auth.Login(r.Context(), body.Login, body.Password, r.UserAgent())
	if errors.Is(err, auth.ErrBadCredentials) {
		h.Limiter.Fail(ip)
		writeError(w, http.StatusUnauthorized, "bad_credentials", "Неверный логин или пароль.")
		return
	}
	if err != nil {
		h.internal(w, r, err)
		return
	}
	h.Limiter.Succeed(ip)
	h.setCookie(w, token)
	writeJSON(w, http.StatusOK, map[string]any{"account": acc})
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request, s session) {
	if err := h.Auth.Logout(r.Context(), s.token); err != nil {
		h.internal(w, r, err)
		return
	}
	clearCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) logoutAll(w http.ResponseWriter, r *http.Request, s session) {
	if err := h.Auth.LogoutAll(r.Context(), s.account); err != nil {
		h.internal(w, r, err)
		return
	}
	clearCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) password(w http.ResponseWriter, r *http.Request, s session) {
	ip := clientIP(r)
	if h.limited(w, ip) {
		return
	}
	var body struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if !decode(w, r, &body) {
		return
	}
	err := h.Auth.ChangePassword(r.Context(), s.token, s.account, body.Current, body.New)
	var ve *auth.ValidationError
	switch {
	case errors.Is(err, auth.ErrBadPassword):
		h.Limiter.Fail(ip)
		writeError(w, http.StatusForbidden, "bad_password", "Текущий пароль неверен.")
		return
	case errors.As(err, &ve):
		writeError(w, http.StatusBadRequest, ve.Code, ve.Message)
		return
	case err != nil:
		h.internal(w, r, err)
		return
	}
	h.Limiter.Succeed(ip)
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) core(w http.ResponseWriter, _ *http.Request, _ session) {
	resp := map[string]any{
		"version":    h.Version,
		"started_at": h.StartedAt.UTC().Format(time.RFC3339),
	}
	if h.UIPort > 0 {
		resp["ui_port"] = h.UIPort
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handler) components(w http.ResponseWriter, _ *http.Request, _ session) {
	list := []system.Status{}
	if h.Components != nil {
		list = h.Components.Statuses()
	}
	writeJSON(w, http.StatusOK, map[string]any{"components": list})
}

func (h *handler) componentEvents(w http.ResponseWriter, r *http.Request, _ session) {
	limit, before := 50, int64(0)
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "bad_request", "limit — от 1 до 200.")
			return
		}
		limit = n
	}
	if v := r.URL.Query().Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "bad_request", "before — номер события.")
			return
		}
		before = n
	}
	events := []store.ComponentEvent{}
	if h.Components != nil {
		var err error
		if events, err = h.Components.Events(r.Context(), limit, before); err != nil {
			h.internal(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (h *handler) limited(w http.ResponseWriter, ip string) bool {
	wait := h.Limiter.Wait(ip)
	if wait <= 0 {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	writeError(w, http.StatusTooManyRequests, "too_many_attempts", "Слишком много неудачных попыток. Подождите и попробуйте снова.")
	return true
}

func (h *handler) internal(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	h.Logger.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal", "Внутренняя ошибка ядра.")
}

func (h *handler) setCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(h.Auth.MaxAge().Seconds()),
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

func clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: CookieName, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func sessionToken(r *http.Request) string {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Ожидается JSON.")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "Запрос не разобран.")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

// static serves files of the web UI. Paths that are not files get
// index.html, so the web's own routes survive a reload.
func static(web fs.FS) http.Handler {
	var index []byte
	if web != nil {
		index, _ = fs.ReadFile(web, "index.html")
	}
	if index == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("AlterMe: веб-интерфейс не собран\n"))
		})
	}
	files := http.FileServerFS(web)
	serveIndex := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(index))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" || name == "index.html" {
			serveIndex(w, r)
			return
		}
		if info, err := fs.Stat(web, name); err == nil && !info.IsDir() {
			if strings.HasPrefix(name, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			files.ServeHTTP(w, r)
			return
		}
		serveIndex(w, r)
	})
}

const csp = "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", csp)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
