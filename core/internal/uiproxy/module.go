package uiproxy

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/server"
)

const moduleCSP = "sandbox; default-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'"

var moduleTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return transport
}()

func (h *handler) modulePage(w http.ResponseWriter, r *http.Request, name, page string, hasSlash bool) {
	hdr := w.Header()
	hdr.Set("Content-Security-Policy", moduleCSP)
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("Referrer-Policy", "no-referrer")
	if manifest.ValidInstanceName(name) != nil {
		writeError(w, http.StatusNotFound, "not_found", "Страница не найдена.")
		return
	}
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" && dest != "document" {
		writeError(w, http.StatusForbidden, "forbidden", "Разрешено только открытие страницы модуля.")
		return
	}
	path := "/" + page
	acc, ok := h.authenticate(w, r, path)
	if !ok {
		return
	}
	if h.Resolve == nil {
		writeError(w, http.StatusNotFound, "not_found", "Страница не найдена.")
		return
	}
	tgt, found, err := h.Resolve(r.Context(), name)
	if err != nil {
		h.Logger.Warn("resolve module ui target", "name", name, "err", err)
		writeError(w, http.StatusBadGateway, "unavailable", "Сервис недоступен.")
		return
	}
	index := slices.IndexFunc(tgt.Pages, func(p manifest.UIPage) bool { return p.Path == path })
	if !found || tgt.URL == nil || len(tgt.Key) != 32 || index < 0 {
		writeError(w, http.StatusNotFound, "not_found", "Страница не найдена.")
		return
	}
	form := tgt.Pages[index].Form
	if r.Method != http.MethodGet && !(form && r.Method == http.MethodPost) {
		allow := "GET"
		if form {
			allow = "GET, POST"
		}
		hdr.Set("Allow", allow)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Метод не разрешён для этой страницы.")
		return
	}
	if form && (!hasSlash || r.URL.RawQuery != "" || r.URL.ForceQuery || !formHost.MatchString(r.Host)) {
		writeError(w, http.StatusBadRequest, "invalid_url", "Неверный адрес формы.")
		return
	}
	if !hasSlash {
		redirectSlash(w, r, name)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var body []byte
	var csrf, spheres string
	if form {
		cookie, _ := r.Cookie(server.CookieName) // Already authenticated.
		csrf = formToken(cookie.Value, name, path)
		if r.Method == http.MethodPost {
			body, ok = readForm(w, r, csrf)
			if !ok {
				return
			}
		}
		if tgt.ModuleID == "raw" && path == "/sources" {
			spheres, err = tgt.sphereIDs(ctx)
			if err != nil {
				writeError(w, http.StatusBadGateway, "unavailable", "Не удалось получить сферы вахтёра.")
				return
			}
		}
		hdr.Set("Content-Security-Policy", formCSP+"https://"+r.Host+r.URL.Path)
		hdr.Set("Referrer-Policy", "same-origin")
	}
	upstream := *tgt.URL
	upstream.Path = path
	upstream.RawQuery = r.URL.RawQuery
	ts := strconv.FormatInt(h.Now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, r.Method, upstream.String(), bytes.NewReader(body))
	if err != nil {
		h.Logger.Warn("prepare module ui request", "name", name, "err", err)
		writeError(w, http.StatusBadGateway, "unavailable", "Сервис недоступен.")
		return
	}
	req.Header.Set("Accept", "text/html")
	req.Header.Set(gate.HeaderAccount, acc.Login)
	req.Header.Set(gate.HeaderRole, acc.Role)
	req.Header.Set(gate.HeaderTime, ts)
	sig := gate.SignProxyRequest(tgt.Key, r.Method, path, acc.Login, acc.Role, ts)
	req.Header.Set(gate.HeaderSig, sig)
	if form {
		if r.Method == http.MethodPost {
			req.Header.Set("Content-Type", formType)
		}
		req.Header.Set("X-AlterMe-CSRF", csrf)
		req.Header.Set("X-AlterMe-Spheres", spheres)
		req.Header.Set("X-AlterMe-Form-Sig", signForm(tgt.Key, sig, csrf, spheres, body))
	}
	// Contact only the resolved container. A redirect must never forward the signature.
	resp, err := moduleTransport.RoundTrip(req)
	if err != nil {
		if r.Context().Err() == nil {
			h.Logger.Warn("module ui upstream error", "name", name, "err", err)
		}
		writeError(w, http.StatusBadGateway, "unavailable", "Сервис временно недоступен.")
		return
	}
	defer resp.Body.Close()
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || contentType != "text/html" || resp.StatusCode != http.StatusOK {
		writeError(w, http.StatusBadGateway, "unavailable", "Модуль не вернул HTML-страницу.")
		return
	}
	// The UI origin is shared with gate. Keep upstream headers and trailers off it.
	hdr.Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.Copy(w, resp.Body)
}
