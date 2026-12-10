// Package server wires the HTTP API and the embedded web UI of the core.
package server

import (
	"encoding/json"
	"io/fs"
	"net/http"
)

// Health is the body of GET /api/health.
type Health struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

// New returns the root handler. web holds the built web UI; when it has no
// index.html the root path answers with a plain notice instead.
func New(version string, web fs.FS) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Health{Status: "ok", Version: version})
	})

	if hasIndex(web) {
		mux.Handle("GET /", http.FileServerFS(web))
	} else {
		mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("AlterMe: веб-интерфейс не собран\n"))
		})
	}

	return securityHeaders(mux)
}

func hasIndex(web fs.FS) bool {
	if web == nil {
		return false
	}
	_, err := fs.Stat(web, "index.html")
	return err == nil
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}
