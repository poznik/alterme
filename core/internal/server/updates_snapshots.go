package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/dlq"
	"github.com/poznik/alterme/core/internal/instances"
	"github.com/poznik/alterme/core/internal/snapshot"
)

// DeadLetters manages JetStream dead-letter messages as the HTTP API sees it.
type DeadLetters interface {
	List(ctx context.Context, f dlq.Filter) ([]dlq.Item, error)
	Retry(ctx context.Context, seq uint64) error
	Discard(ctx context.Context, seq uint64) error
}

// Snapshots manages encrypted installation snapshots as the HTTP API sees it.
type Snapshots interface {
	Status(ctx context.Context) (snapshot.StatusView, error)
	UpdateSettings(ctx context.Context, enabled bool, hourUTC, keep int) error
	StartCreate(ctx context.Context, kind string) error
	OpenDownload(ctx context.Context, id string) (filename string, f *os.File, size int64, err error)
	Delete(ctx context.Context, id string) error
}

func (h *handler) snapshotPassword(w http.ResponseWriter, r *http.Request, s session) {
	ip := clientIP(r)
	if h.limited(w, ip) {
		return
	}
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if !decode(w, r, &body) {
		return
	}
	err := h.Auth.ChangeSnapshotPassword(r.Context(), s.account, body.CurrentPassword, body.NewPassword)
	var ve *auth.ValidationError
	switch {
	case errors.Is(err, auth.ErrBadPassword):
		h.Limiter.Fail(ip)
		writeError(w, http.StatusForbidden, "bad_password", "Текущий пароль входа неверен.")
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

func (h *handler) instanceUpdates(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusNotFound, "not_found", "Экземпляр не найден.")
		return
	}
	list, err := h.Instances.AvailableUpdates(r.Context(), r.PathValue("name"))
	if err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"updates": list})
}

func (h *handler) instanceUpdate(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	var req instances.UpdateRequest
	if !decode(w, r, &req) {
		return
	}
	sum, err := h.Instances.Update(r.Context(), r.PathValue("name"), req)
	if err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, sum)
}

func (h *handler) instanceBackups(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusNotFound, "not_found", "Экземпляр не найден.")
		return
	}
	list, err := h.Instances.ListBackups(r.Context(), r.PathValue("name"))
	if err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"backups": list})
}

func (h *handler) instanceRollback(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	var body struct {
		BackupID string `json:"backup_id"`
	}
	if r.ContentLength != 0 {
		if !decode(w, r, &body) {
			return
		}
	}
	sum, err := h.Instances.Rollback(r.Context(), r.PathValue("name"), body.BackupID)
	if err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, sum)
}

func (h *handler) deadLettersList(w http.ResponseWriter, r *http.Request, _ session) {
	if h.DeadLetters == nil {
		writeJSON(w, http.StatusOK, map[string]any{"items": []dlq.Item{}})
		return
	}
	q := r.URL.Query()
	var limit int
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "bad_request", "limit — от 1 до 200.")
			return
		}
		limit = n
	}
	var before uint64
	if v := q.Get("before"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "bad_request", "before — номер сообщения.")
			return
		}
		before = n
	}
	items, err := h.DeadLetters.List(r.Context(), dlq.Filter{
		Instance:  q.Get("instance"),
		Reason:    q.Get("reason"),
		Limit:     limit,
		BeforeSeq: before,
	})
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) deadLetterRetry(w http.ResponseWriter, r *http.Request, _ session) {
	if h.DeadLetters == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Шина не подключена.")
		return
	}
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil || seq == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "Некорректный номер сообщения.")
		return
	}
	if err := h.DeadLetters.Retry(r.Context(), seq); err != nil {
		if errors.Is(err, dlq.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, "dlq_retry", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) deadLetterDiscard(w http.ResponseWriter, r *http.Request, _ session) {
	if h.DeadLetters == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Шина не подключена.")
		return
	}
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil || seq == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "Некорректный номер сообщения.")
		return
	}
	if err := h.DeadLetters.Discard(r.Context(), seq); err != nil {
		if errors.Is(err, dlq.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, "dlq_discard", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) snapshotsList(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Snapshots == nil {
		writeJSON(w, http.StatusOK, snapshot.StatusView{Snapshots: []snapshot.Item{}})
		return
	}
	view, err := h.Snapshots.Status(r.Context())
	if err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *handler) snapshotsCreate(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Snapshots == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Снимки не настроены.")
		return
	}
	err := h.Snapshots.StartCreate(r.Context(), "manual")
	switch {
	case errors.Is(err, snapshot.ErrBusy):
		writeError(w, http.StatusConflict, "busy", err.Error())
		return
	case errors.Is(err, snapshot.ErrNoSnapshotKey):
		writeError(w, http.StatusConflict, "no_snapshot_key", err.Error())
		return
	case err != nil:
		h.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}

func (h *handler) snapshotsSettings(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Snapshots == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Снимки не настроены.")
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
		HourUTC int  `json:"hour_utc"`
		Keep    int  `json:"keep"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := h.Snapshots.UpdateSettings(r.Context(), body.Enabled, body.HourUTC, body.Keep); err != nil {
		if errors.Is(err, snapshot.ErrBadSettings) {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		h.internal(w, r, err)
		return
	}
	view, err := h.Snapshots.Status(r.Context())
	if err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *handler) snapshotDownload(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Snapshots == nil {
		writeError(w, http.StatusNotFound, "not_found", "Снимок не найден.")
		return
	}
	filename, f, size, err := h.Snapshots.OpenDownload(r.Context(), r.PathValue("id"))
	if errors.Is(err, snapshot.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if err != nil {
		h.internal(w, r, err)
		return
	}
	defer func() { _ = f.Close() }()

	// Large snapshot streams can outlive http.Server.WriteTimeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, f); err != nil {
		h.Logger.Debug("snapshot download interrupted", "id", r.PathValue("id"), "err", err)
	}
}

func (h *handler) snapshotDelete(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Snapshots == nil {
		writeError(w, http.StatusNotFound, "not_found", "Снимок не найден.")
		return
	}
	err := h.Snapshots.Delete(r.Context(), r.PathValue("id"))
	if errors.Is(err, snapshot.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if err != nil {
		h.internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
