package gate

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestHTTPProxyAuthAndEndpoints(t *testing.T) {
	svc, now := openTestService(t)
	key := bytes.Repeat([]byte{0x11}, 32)
	h := NewHTTPHandler(svc, func() ([]byte, error) { return key, nil }, nil)

	// Unsigned request is refused with 403.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unsigned status: %d", rec.Code)
	}

	// Expired signature is refused with 403.
	oldTS := strconv.FormatInt(now.Unix()-120, 10)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set(HeaderAccount, "alice")
	req.Header.Set(HeaderRole, "owner")
	req.Header.Set(HeaderTime, oldTS)
	req.Header.Set(HeaderSig, SignProxyRequest(key, http.MethodGet, "/api/status", "alice", "owner", oldTS))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expired sig status: %d", rec.Code)
	}

	// Valid signature passes and reads status + core port.
	ts := strconv.FormatInt(now.Unix(), 10)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set(HeaderAccount, "alice")
	req.Header.Set(HeaderRole, "owner")
	req.Header.Set(HeaderTime, ts)
	req.Header.Set(HeaderCorePort, "8443")
	req.Header.Set(HeaderSig, SignProxyRequest(key, http.MethodGet, "/api/status", "alice", "owner", ts))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid sig status: %d %s", rec.Code, rec.Body.String())
	}
	var st struct {
		KID      string `json:"kid"`
		CorePort string `json:"core_port"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.KID == "" || st.CorePort != "8443" {
		t.Fatalf("unexpected status body: %s err=%v", rec.Body.String(), err)
	}

	// Deleting an in-use sphere returns 409.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/spheres/work", nil)
	req.Header.Set(HeaderAccount, "alice")
	req.Header.Set(HeaderRole, "owner")
	req.Header.Set(HeaderTime, ts)
	req.Header.Set(HeaderSig, SignProxyRequest(key, http.MethodDelete, "/api/spheres/work", "alice", "owner", ts))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete used sphere: %d %s", rec.Code, rec.Body.String())
	}
}
