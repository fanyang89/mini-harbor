package httpapi

import (
	"context"
	"errors"
	"mime"
	"net/http"

	"github.com/fanyang89/mini-harbor/internal/organization"
)

type registryGCStore interface {
	GCJobs(context.Context) ([]organization.GCJob, error)
	QueueGC(context.Context, string, int) (organization.GCJob, error)
}

// EnableRegistryGC must be called before serving requests.
func (h *Handler) EnableRegistryGC(store registryGCStore, replicas int) {
	h.server.gcStore, h.server.gcReplicas = store, replicas
}

func (s *server) registryGC(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.gcStore == nil {
		writeError(w, http.StatusNotFound, "Registry GC is disabled")
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Use application/json")
		return
	}
	var input struct {
		PreviewID    string `json:"previewId"`
		Confirmation string `json:"confirmation"`
		Backup       bool   `json:"backup"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if !decodeBody(w, r, &input) {
		return
	}
	switch r.PathValue("action") {
	case "history":
		jobs, err := s.gcStore.GCJobs(r.Context())
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "Registry GC history unavailable")
			return
		}
		writeJSON(w, http.StatusOK, jobs)
		return
	case "preview":
		if input.PreviewID != "" || input.Confirmation != "" || input.Backup {
			writeError(w, http.StatusBadRequest, "Preview accepts no execution options")
			return
		}
	case "execute":
		if input.PreviewID == "" || input.Confirmation != "GC" || !input.Backup {
			writeError(w, http.StatusBadRequest, "Confirm the backup, preview and GC operation")
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	job, err := s.gcStore.QueueGC(r.Context(), input.PreviewID, s.gcReplicas)
	switch {
	case errors.Is(err, organization.ErrGCConflict):
		writeError(w, http.StatusConflict, "Check active jobs, Registry replica count and preview expiry")
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "Check Registry GC history before retrying")
	default:
		writeJSON(w, http.StatusAccepted, job)
	}
}
