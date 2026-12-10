package gate

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	// ProxyHMACWindow is the allowed clock skew on signed proxy headers.
	ProxyHMACWindow = 60 * time.Second
	maxHTTPBody     = 64 << 10
)

// Header names set by the core's UI proxy and verified by gate.
const (
	HeaderAccount  = "X-AlterMe-Account"
	HeaderRole     = "X-AlterMe-Role"
	HeaderTime     = "X-AlterMe-Time"
	HeaderSig      = "X-AlterMe-Sig"
	HeaderCorePort = "X-AlterMe-Core-Port"
)

// SignProxyRequest computes the HMAC-SHA256 signature verified by the gatekeeper HTTP server.
func SignProxyRequest(key []byte, method, reqPath, account, role, unixTime string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(method + "\n" + reqPath + "\n" + account + "\n" + role + "\n" + unixTime))
	return hex.EncodeToString(mac.Sum(nil))
}

// NewHTTPHandler builds the gatekeeper's HTTP handler (API + embedded UI),
// verifying the core proxy HMAC signature on every request.
func NewHTTPHandler(svc *Service, keyFn func() ([]byte, error), web fs.FS) http.Handler {
	h := &httpHandler{svc: svc, keyFn: keyFn}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/spheres", h.spheresList)
	mux.HandleFunc("POST /api/spheres", h.sphereCreate)
	mux.HandleFunc("PUT /api/spheres/{id}", h.sphereUpdate)
	mux.HandleFunc("DELETE /api/spheres/{id}", h.sphereDelete)
	mux.HandleFunc("GET /api/members", h.membersList)
	mux.HandleFunc("POST /api/members", h.memberCreate)
	mux.HandleFunc("GET /api/members/{id}", h.memberGet)
	mux.HandleFunc("PUT /api/members/{id}", h.memberUpdate)
	mux.HandleFunc("DELETE /api/members/{id}", h.memberDelete)
	mux.HandleFunc("GET /api/places", h.placesList)
	mux.HandleFunc("POST /api/places", h.placeCreate)
	mux.HandleFunc("GET /api/places/{id}", h.placeGet)
	mux.HandleFunc("PUT /api/places/{id}", h.placeUpdate)
	mux.HandleFunc("DELETE /api/places/{id}", h.placeDelete)
	mux.HandleFunc("GET /api/acts", h.actsList)
	mux.HandleFunc("GET /api/instances", h.instancesList)
	mux.HandleFunc("GET /api/keys", h.keysList)
	mux.HandleFunc("POST /api/keys/rotate", h.keysRotate)
	mux.HandleFunc("GET /api/log", h.logList)
	mux.HandleFunc("POST /api/canary", h.canaryRun)
	mux.HandleFunc("GET /api/status", h.statusGet)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeErr(w, http.StatusNotFound, "not_found", "Нет такого метода.")
	})
	mux.Handle("/", staticHandler(web))

	return h.requireProxyAuth(mux)
}

type httpHandler struct {
	svc   *Service
	keyFn func() ([]byte, error)
}

func (h *httpHandler) requireProxyAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, err := h.keyFn()
		if err != nil || len(key) == 0 {
			writeErr(w, http.StatusServiceUnavailable, "unavailable", "Ключ прокси недоступен.")
			return
		}
		account := r.Header.Get(HeaderAccount)
		role := r.Header.Get(HeaderRole)
		tsRaw := r.Header.Get(HeaderTime)
		sigHex := r.Header.Get(HeaderSig)
		if account == "" || role != "owner" || tsRaw == "" || sigHex == "" {
			writeErr(w, http.StatusForbidden, "forbidden", "Требуется подпись прокси ядра.")
			return
		}
		ts, err := strconv.ParseInt(tsRaw, 10, 64)
		if err != nil {
			writeErr(w, http.StatusForbidden, "forbidden", "Некорректная метка времени.")
			return
		}
		delta := h.svc.now().UTC().Sub(time.Unix(ts, 0).UTC())
		if delta < -ProxyHMACWindow || delta > ProxyHMACWindow {
			writeErr(w, http.StatusForbidden, "forbidden", "Подпись прокси просрочена.")
			return
		}
		gotSig, err := hex.DecodeString(sigHex)
		if err != nil {
			writeErr(w, http.StatusForbidden, "forbidden", "Некорректная подпись прокси.")
			return
		}
		expectedHex := SignProxyRequest(key, r.Method, r.URL.Path, account, role, tsRaw)
		expectedSig, _ := hex.DecodeString(expectedHex)
		if !hmac.Equal(gotSig, expectedSig) {
			writeErr(w, http.StatusForbidden, "forbidden", "Подпись прокси не прошла проверку.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *httpHandler) spheresList(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.store.Spheres(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spheres": list})
}

func (h *httpHandler) sphereCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	sp, err := h.svc.store.CreateSphere(r.Context(), body.ID, body.Title, h.svc.now().UTC())
	if err != nil {
		h.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sp)
}

func (h *httpHandler) sphereUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	sp, err := h.svc.store.UpdateSphere(r.Context(), r.PathValue("id"), body.Title)
	if err != nil {
		h.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sp)
}

func (h *httpHandler) sphereDelete(w http.ResponseWriter, r *http.Request) {
	err := h.svc.store.DeleteSphere(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeStoreErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *httpHandler) membersList(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.store.Members(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": list})
}

func (h *httpHandler) memberCreate(w http.ResponseWriter, r *http.Request) {
	var req Member
	if !decodeJSON(w, r, &req) {
		return
	}
	m, err := h.svc.store.CreateMember(r.Context(), req, h.svc.now().UTC())
	if err != nil {
		h.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

func (h *httpHandler) memberGet(w http.ResponseWriter, r *http.Request) {
	m, err := h.svc.store.Member(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *httpHandler) memberUpdate(w http.ResponseWriter, r *http.Request) {
	var req Member
	if !decodeJSON(w, r, &req) {
		return
	}
	req.ID = r.PathValue("id")
	m, err := h.svc.store.UpdateMember(r.Context(), req)
	if err != nil {
		h.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *httpHandler) memberDelete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.store.DeleteMember(r.Context(), r.PathValue("id")); err != nil {
		h.writeStoreErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *httpHandler) placesList(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.store.Places(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"places": list})
}

func (h *httpHandler) placeCreate(w http.ResponseWriter, r *http.Request) {
	var req Place
	if !decodeJSON(w, r, &req) {
		return
	}
	p, err := h.svc.store.CreatePlace(r.Context(), req, h.svc.now().UTC())
	if err != nil {
		h.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (h *httpHandler) placeGet(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.store.Place(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *httpHandler) placeUpdate(w http.ResponseWriter, r *http.Request) {
	var req Place
	if !decodeJSON(w, r, &req) {
		return
	}
	req.ID = r.PathValue("id")
	p, err := h.svc.store.UpdatePlace(r.Context(), req)
	if err != nil {
		h.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *httpHandler) placeDelete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.store.DeletePlace(r.Context(), r.PathValue("id")); err != nil {
		h.writeStoreErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *httpHandler) actsList(w http.ResponseWriter, r *http.Request) {
	acts, err := h.svc.store.Acts(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"acts": acts})
}

func (h *httpHandler) instancesList(w http.ResponseWriter, r *http.Request) {
	insts, err := h.svc.store.Instances(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"instances": insts})
}

func (h *httpHandler) keysList(w http.ResponseWriter, r *http.Request) {
	keys, err := h.svc.store.ListKeys(r.Context(), h.svc.now().UTC())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	type keyView struct {
		KID       string     `json:"kid"`
		Active    bool       `json:"active"`
		CreatedAt time.Time  `json:"created_at"`
		RetireAt  *time.Time `json:"retire_at,omitempty"`
	}
	out := make([]keyView, len(keys))
	for i, k := range keys {
		out[i] = keyView{
			KID:       k.KID,
			Active:    k.RetireAt == nil,
			CreatedAt: k.CreatedAt,
			RetireAt:  k.RetireAt,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

func (h *httpHandler) keysRotate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Urgent bool `json:"urgent"`
	}
	if r.ContentLength != 0 && !decodeJSON(w, r, &body) {
		return
	}
	k, err := h.svc.store.RotateKey(r.Context(), body.Urgent, h.svc.now().UTC(), RetireGrace)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"kid":        k.KID,
		"created_at": k.CreatedAt,
		"urgent":     body.Urgent,
	})
}

func (h *httpHandler) logList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var before int64
	if raw := q.Get("before"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeErr(w, http.StatusBadRequest, "bad_request", "Некорректный параметр before.")
			return
		}
		before = v
	}
	entries, err := h.svc.store.PassLogs(r.Context(), q.Get("source"), q.Get("result"), before, 100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (h *httpHandler) canaryRun(w http.ResponseWriter, r *http.Request) {
	sum := h.svc.RunCanary(r.Context())
	writeJSON(w, http.StatusOK, sum)
}

func (h *httpHandler) statusGet(w http.ResponseWriter, r *http.Request) {
	st, err := h.svc.Status(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"kid":        st.KID,
		"issued_24h": st.Issued24h,
		"denied_24h": st.Denied24h,
		"canary":     st.Canary,
		"core_port":  r.Header.Get(HeaderCorePort),
	})
}

func (h *httpHandler) writeStoreErr(w http.ResponseWriter, err error) {
	var inUse *SphereInUseError
	switch {
	case errors.As(err, &inUse):
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "in_use",
			"message": inUse.Error(),
			"used_by": inUse.UsedBy,
		})
	case errors.Is(err, ErrOwnerProtected), errors.Is(err, ErrConflict):
		writeErr(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrBadInput):
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxHTTPBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "Некорректный JSON.")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": code, "message": msg})
}

func staticHandler(web fs.FS) http.Handler {
	if web == nil {
		return http.NotFoundHandler()
	}
	if _, err := fs.Stat(web, "index.html"); err != nil {
		return http.NotFoundHandler()
	}
	files := http.FileServerFS(web)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if p == "" {
			p = "index.html"
		}
		if f, err := web.Open(p); err == nil {
			_ = f.Close()
			if strings.HasPrefix(p, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			files.ServeHTTP(w, r)
			return
		}
		if strings.Contains(path.Base(p), ".") {
			http.NotFound(w, r)
			return
		}
		// Serve index.html directly so FileServerFS does not redirect /index.html to /.
		b, err := fs.ReadFile(web, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})
}
