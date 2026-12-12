package httpapi

import (
	"net/http"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/jobs"
)

type thumbnailJobsHandler struct {
	cfg     config.WorkerConfig
	jobsSvc *jobs.Service
}

func (h *thumbnailJobsHandler) handleAcceptBatch(w http.ResponseWriter, r *http.Request) {
	items, err := decodeThumbnailJobsBatch(w, r, h.cfg.HTTP.MaxBodyBytes)
	if err != nil {
		writeError(w, err)
		return
	}

	resp, err := h.jobsSvc.AcceptBatch(r.Context(), items)
	if err != nil {
		writeError(w, err)
		return
	}

	writeJSON(w, http.StatusAccepted, resp)
}
