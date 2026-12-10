package uiproxy

import (
	"context"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/manifest"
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
	if r.Method != http.MethodGet {
		hdr.Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Страницы модулей доступны только по GET.")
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
	if !found || tgt.URL == nil || len(tgt.Key) != 32 || !slices.ContainsFunc(tgt.Pages, func(p manifest.UIPage) bool {
		return p.Path == path
	}) {
		writeError(w, http.StatusNotFound, "not_found", "Страница не найдена.")
		return
	}
	if !hasSlash {
		redirectSlash(w, r, name)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	upstream := *tgt.URL
	upstream.Path = path
	upstream.RawQuery = r.URL.RawQuery
	ts := strconv.FormatInt(h.Now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.String(), nil)
	if err != nil {
		h.Logger.Warn("prepare module ui request", "name", name, "err", err)
		writeError(w, http.StatusBadGateway, "unavailable", "Сервис недоступен.")
		return
	}
	req.Header.Set("Accept", "text/html")
	req.Header.Set(gate.HeaderAccount, acc.Login)
	req.Header.Set(gate.HeaderRole, acc.Role)
	req.Header.Set(gate.HeaderTime, ts)
	req.Header.Set(gate.HeaderSig, gate.SignProxyRequest(tgt.Key, http.MethodGet, path, acc.Login, acc.Role, ts))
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
