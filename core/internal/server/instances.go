package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/poznik/alterme/core/internal/catalog"
	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/instances"
	"github.com/poznik/alterme/core/internal/manifest"
)

// Catalog is the catalog service as the HTTP API sees it.
type Catalog interface {
	Snapshot() catalog.Snapshot
	Refresh(ctx context.Context) error
	Find(id, version string) (*manifest.Manifest, bool)
}

// Instances is the instance manager as the HTTP API sees it.
type Instances interface {
	DefaultName(ctx context.Context, moduleID string) (string, error)
	Install(ctx context.Context, req instances.InstallRequest) (instances.Summary, error)
	List(ctx context.Context) ([]instances.Summary, error)
	Get(ctx context.Context, name string) (instances.Detail, error)
	UpdateConfig(ctx context.Context, name string, raw map[string]any) (bool, error)
	UpdateSecrets(ctx context.Context, name string, secrets map[string]string) error
	UpdateServiceSpheres(ctx context.Context, name string, spheres []string) error
	GateSpheres(ctx context.Context) ([]gate.Sphere, error)
	StartInstance(ctx context.Context, name string) error
	StopInstance(ctx context.Context, name string) error
	Remove(ctx context.Context, name, confirm string) error
	Logs(ctx context.Context, name string, tail int) (string, error)
	AvailableUpdates(ctx context.Context, name string) ([]instances.UpdateOption, error)
	Update(ctx context.Context, name string, req instances.UpdateRequest) (instances.Summary, error)
	ListBackups(ctx context.Context, name string) ([]instances.BackupSummary, error)
	Rollback(ctx context.Context, name, backupID string) (instances.Summary, error)
}

func (h *handler) catalogSnapshot(w http.ResponseWriter, _ *http.Request, _ session) {
	if h.Catalog == nil {
		writeJSON(w, http.StatusOK, catalog.Snapshot{Modules: []catalog.ModuleSummary{}})
		return
	}
	writeJSON(w, http.StatusOK, h.Catalog.Snapshot())
}

func (h *handler) catalogRefresh(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Catalog == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Каталог не подключён.")
		return
	}
	if err := h.Catalog.Refresh(r.Context()); err != nil {
		writeError(w, http.StatusBadGateway, "catalog_refresh", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, h.Catalog.Snapshot())
}

func (h *handler) catalogVersion(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Catalog == nil {
		writeError(w, http.StatusNotFound, "not_found", "Каталог не подключён.")
		return
	}
	id := r.PathValue("id")
	ver := r.PathValue("version")
	mod, ok := h.Catalog.Find(id, ver)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "Версия модуля не найдена в каталоге.")
		return
	}
	lines := manifest.Consent(mod)
	hash := manifest.RightsHash(lines)
	defName := mod.ID
	if h.Instances != nil {
		if n, err := h.Instances.DefaultName(r.Context(), mod.ID); err == nil {
			defName = n
		}
	}
	secrets := mod.Secrets
	if secrets == nil {
		secrets = []manifest.Secret{}
	}
	resp := map[string]any{
		"manifest":      mod.Raw,
		"rights":        lines,
		"rights_sha256": hash,
		"config_schema": mod.Config,
		"secrets":       secrets,
		"default_name":  defName,
	}
	if mod.Data.Access == "service" && h.Instances != nil {
		if spheres, err := h.Instances.GateSpheres(r.Context()); err == nil {
			resp["spheres"] = spheres
		} else {
			resp["spheres"] = []gate.Sphere{}
			resp["spheres_error"] = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handler) instancesList(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeJSON(w, http.StatusOK, map[string]any{"instances": []instances.Summary{}})
		return
	}
	list, err := h.Instances.List(r.Context())
	if err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"instances": list})
}

func (h *handler) instancesInstall(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	var req instances.InstallRequest
	if !decode(w, r, &req) {
		return
	}
	sum, err := h.Instances.Install(r.Context(), req)
	if err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, sum)
}

func (h *handler) instanceGet(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusNotFound, "not_found", "Экземпляр не найден.")
		return
	}
	det, err := h.Instances.Get(r.Context(), r.PathValue("name"))
	if err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, det)
}

func (h *handler) instanceConfig(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	var body struct {
		Config map[string]any `json:"config"`
	}
	if !decode(w, r, &body) {
		return
	}
	restarted, err := h.Instances.UpdateConfig(r.Context(), r.PathValue("name"), body.Config)
	if err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"restarted": restarted})
}

func (h *handler) instanceSecrets(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	var body map[string]string
	if !decodeMap(w, r, &body) {
		return
	}
	if err := h.Instances.UpdateSecrets(r.Context(), r.PathValue("name"), body); err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) instanceServiceSpheres(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	var body struct {
		Spheres []string `json:"spheres"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := h.Instances.UpdateServiceSpheres(r.Context(), r.PathValue("name"), body.Spheres); err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) instanceStart(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	if err := h.Instances.StartInstance(r.Context(), r.PathValue("name")); err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) instanceStop(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	if err := h.Instances.StopInstance(r.Context(), r.PathValue("name")); err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) instanceRemove(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Ядро запущено без Docker.")
		return
	}
	var body struct {
		Confirm string `json:"confirm"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := h.Instances.Remove(r.Context(), r.PathValue("name"), body.Confirm); err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) instanceLogs(w http.ResponseWriter, r *http.Request, _ session) {
	if h.Instances == nil {
		writeError(w, http.StatusNotFound, "not_found", "Экземпляр не найден.")
		return
	}
	tail := 200
	if v := r.URL.Query().Get("tail"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 2000 {
			writeError(w, http.StatusBadRequest, "bad_request", "tail — от 1 до 2000.")
			return
		}
		tail = n
	}
	logs, err := h.Instances.Logs(r.Context(), r.PathValue("name"), tail)
	if err != nil {
		h.writeInstanceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"logs": logs})
}

func (h *handler) writeInstanceError(w http.ResponseWriter, r *http.Request, err error) {
	var ce *instances.ConfigError
	switch {
	case errors.As(err, &ce):
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "invalid_config",
			"message": ce.Error(),
			"fields":  ce.Fields,
		})
	case errors.Is(err, instances.ErrModuleNotFound), errors.Is(err, instances.ErrInstanceNotFound), errors.Is(err, instances.ErrBackupNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, instances.ErrRightsChanged):
		writeError(w, http.StatusConflict, "rights_changed", err.Error())
	case errors.Is(err, instances.ErrJetStreamQuota):
		writeError(w, http.StatusConflict, "jetstream_quota", err.Error())
	case errors.Is(err, instances.ErrQuotaUnavailable):
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
	case errors.Is(err, instances.ErrBusy):
		writeError(w, http.StatusConflict, "busy", err.Error())
	case errors.Is(err, instances.ErrNameTaken), errors.Is(err, instances.ErrSingleInstance), errors.Is(err, instances.ErrInstalling), errors.Is(err, instances.ErrStreamConflict):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, instances.ErrGateUnavailable):
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
	case errors.Is(err, instances.ErrInvalidName),
		errors.Is(err, instances.ErrRightsMismatch),
		errors.Is(err, instances.ErrMissingSecret),
		errors.Is(err, instances.ErrInvalidSecret),
		errors.Is(err, instances.ErrInvalidServiceSpheres),
		errors.Is(err, instances.ErrInvalidVersion),
		errors.Is(err, instances.ErrBadConfirm):
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	default:
		h.internal(w, r, err)
	}
}

func decodeMap(w http.ResponseWriter, r *http.Request, v *map[string]string) bool {
	if !decode(w, r, v) {
		return false
	}
	if *v == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "Ожидается JSON-объект.")
		return false
	}
	return true
}
