// Package uiproxy serves module and gatekeeper web pages on a separate HTTPS
// origin (--ui-listen :8444), verifying the core session, stripping cookies
// and signing forwarded requests with an HMAC secret.
package uiproxy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/server"
)

// Target describes an upstream HTTP server reachable via /ui/<name>/.
type Target struct {
	ModuleID    string
	GateSpheres func(context.Context) ([]gate.Sphere, error)
	URL         *url.URL
	Key         []byte
	Pages       []manifest.UIPage
}

// Resolver maps a UI target name (e.g. "gate") to its upstream URL and HMAC key.
type Resolver func(ctx context.Context, name string) (Target, bool, error)

// Config configures the UI proxy HTTP handler.
type Config struct {
	Auth     *auth.Service
	CorePort int
	Resolve  Resolver
	Logger   *slog.Logger
	Now      func() time.Time
}

// New builds the root handler for the --ui-listen server.
func New(cfg Config) http.Handler {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	h := &handler{Config: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("/ui/gate", func(w http.ResponseWriter, r *http.Request) {
		redirectSlash(w, r, "gate")
	})
	mux.HandleFunc("/ui/gate/{rest...}", h.proxy)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, h.loginURL(r), http.StatusFound)
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "Страница не найдена.")
	})

	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusForbidden, "cross_origin", "Запрос с чужого сайта отклонён.")
	}))
	return securityHeaders(cop.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/ui/"); ok {
			name, page, hasSlash := strings.Cut(rest, "/")
			if name != "gate" {
				h.modulePage(w, r, name, page, hasSlash)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})))
}

type handler struct {
	Config
}

func redirectSlash(w http.ResponseWriter, r *http.Request, name string) {
	target := "/ui/" + name + "/"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusTemporaryRedirect)
}

func (h *handler) proxy(w http.ResponseWriter, r *http.Request) {
	const name = "gate"
	rest := "/" + strings.TrimPrefix(r.PathValue("rest"), "/")

	acc, ok := h.authenticate(w, r, rest)
	if !ok {
		return
	}

	if h.Resolve == nil {
		writeError(w, http.StatusNotFound, "not_found", "Страница не найдена.")
		return
	}
	tgt, found, err := h.Resolve(r.Context(), name)
	if err != nil {
		h.Logger.Warn("resolve ui target", "name", name, "err", err)
		writeError(w, http.StatusBadGateway, "unavailable", "Сервис недоступен.")
		return
	}
	if !found || tgt.URL == nil || len(tgt.Key) == 0 {
		writeError(w, http.StatusNotFound, "not_found", "Страница не найдена.")
		return
	}

	ts := strconv.FormatInt(h.Now().UTC().Unix(), 10)
	sig := gate.SignProxyRequest(tgt.Key, r.Method, rest, acc.Login, acc.Role, ts)
	corePort := strconv.Itoa(h.CorePort)

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(tgt.URL)
			pr.Out.URL.Path = rest
			pr.Out.URL.RawPath = ""
			pr.Out.Header.Del("Cookie")
			for k := range pr.Out.Header {
				if strings.HasPrefix(strings.ToLower(k), "x-alterme-") {
					pr.Out.Header.Del(k)
				}
			}
			pr.Out.Header.Set(gate.HeaderAccount, acc.Login)
			pr.Out.Header.Set(gate.HeaderRole, acc.Role)
			pr.Out.Header.Set(gate.HeaderTime, ts)
			pr.Out.Header.Set(gate.HeaderSig, sig)
			if h.CorePort > 0 {
				pr.Out.Header.Set(gate.HeaderCorePort, corePort)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			if req.Context().Err() == nil {
				h.Logger.Warn("ui proxy upstream error", "target", name, "err", err)
			}
			writeError(w, http.StatusBadGateway, "unavailable", "Сервис временно недоступен.")
		},
	}
	rp.ServeHTTP(w, r)
}

func (h *handler) authenticate(w http.ResponseWriter, r *http.Request, subPath string) (auth.Account, bool) {
	wantsJSON := strings.HasPrefix(subPath, "/api/") || strings.Contains(r.Header.Get("Accept"), "application/json")
	c, err := r.Cookie(server.CookieName)
	if err != nil || c.Value == "" {
		h.unauthorized(w, r, wantsJSON)
		return auth.Account{}, false
	}
	acc, err := h.Auth.Authenticate(r.Context(), c.Value)
	if errors.Is(err, auth.ErrNoSession) {
		h.unauthorized(w, r, wantsJSON)
		return auth.Account{}, false
	}
	if err != nil {
		h.Logger.Error("ui proxy auth failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "Внутренняя ошибка ядра.")
		return auth.Account{}, false
	}
	if acc.Role != "owner" {
		writeError(w, http.StatusForbidden, "forbidden", "Доступ разрешён только владельцу.")
		return auth.Account{}, false
	}
	return acc, true
}

func (h *handler) unauthorized(w http.ResponseWriter, r *http.Request, wantsJSON bool) {
	if wantsJSON {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Нужно войти.")
		return
	}
	http.Redirect(w, r, h.loginURL(r), http.StatusFound)
}

func (h *handler) loginURL(r *http.Request) string {
	host := r.Host
	if hst, _, err := net.SplitHostPort(host); err == nil {
		host = hst
	}
	if host == "" {
		host = "localhost"
	}
	port := h.CorePort
	if port <= 0 {
		port = 8443
	}
	return "https://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/login"
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "message": msg})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr := w.Header()
		hdr.Set("X-Content-Type-Options", "nosniff")
		hdr.Set("X-Frame-Options", "DENY")
		hdr.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}
