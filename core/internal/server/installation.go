package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/poznik/alterme/core/internal/instances"
)

// Installation manages installation-wide settings (decision 119).
type Installation interface {
	Installation(ctx context.Context) (instances.Installation, error)
	SetTimezone(ctx context.Context, tz string) (instances.TimezoneResult, error)
}

func (h *handler) installationGet(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Installation == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	view, err := h.Installation.Installation(r.Context())
	if err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *handler) installationSet(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Installation == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	var body struct {
		Timezone string `json:"timezone"`
	}
	if !decode(w, r, &body) {
		return
	}
	res, err := h.Installation.SetTimezone(r.Context(), body.Timezone)
	if errors.Is(err, instances.ErrBadTimezone) {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if err != nil {
		h.internal(w, r, err)
		return
	}
	view, err := h.Installation.Installation(r.Context())
	if err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		instances.Installation
		instances.TimezoneResult
	}{view, res})
}
