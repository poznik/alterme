package uiproxy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/poznik/alterme/core/internal/gate"
)

const (
	formCSP      = "sandbox allow-forms allow-same-origin; default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'; form-action "
	formType     = "application/x-www-form-urlencoded"
	maxFormBytes = 64 << 10
)

// Never interpolate wildcards or CSP delimiters from Host into form-action.
var formHost = regexp.MustCompile(`^([a-zA-Z0-9.-]+|\[[0-9a-fA-F:.]+\])(:[0-9]+)?$`)

func formToken(session, name, path string) string {
	mac := hmac.New(sha256.New, []byte(session))
	mac.Write([]byte("csrf-v1\n" + name + "\n" + path))
	return hex.EncodeToString(mac.Sum(nil))
}

func signForm(key []byte, sig, csrf, spheres string, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("form-v1\n" + sig + "\n" + csrf + "\n" + spheres + "\n"))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func readForm(w http.ResponseWriter, r *http.Request, csrf string) ([]byte, bool) {
	origins := r.Header.Values("Origin")
	if len(origins) != 1 || origins[0] != "https://"+r.Host {
		writeError(w, http.StatusForbidden, "cross_origin", "Неверный источник формы.")
		return nil, false
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != formType || len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Encoding") != "" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_type", "Неверный формат формы.")
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFormBytes))
	if err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "Форма слишком большая.")
		} else {
			writeError(w, http.StatusBadRequest, "invalid_form", "Не удалось прочитать форму.")
		}
		return nil, false
	}
	fields, err := url.ParseQuery(string(body))
	if err != nil || len(fields["_csrf"]) != 1 || !hmac.Equal([]byte(fields.Get("_csrf")), []byte(csrf)) {
		writeError(w, http.StatusForbidden, "invalid_csrf", "Обнови страницу и отправь форму заново.")
		return nil, false
	}
	return body, true
}

func (t Target) sphereIDs(ctx context.Context) (string, error) {
	if t.GateSpheres == nil {
		return "", errors.New("gate unavailable")
	}
	spheres, err := t.GateSpheres(ctx)
	if err != nil {
		return "", err
	}
	ids := make([]string, len(spheres))
	for i, sphere := range spheres {
		if err := gate.ValidSphereID(sphere.ID); err != nil {
			return "", err
		}
		ids[i] = sphere.ID
	}
	return strings.Join(ids, ","), nil
}
