package httpapi

import (
	"log/slog"
	"net/http"
	"time"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/jobs"
	"reallive/media-worker/internal/queue"
)

const (
	batchPath       = "/internal/api/thumbnail-jobs/batch"
	healthLivePath  = "/health/live"
	healthReadyPath = "/health/ready"
)

// NewHandler constructs the HTTP handler exposing the thumbnail batch intake
// and health probe endpoints.
func NewHandler(
	cfg config.WorkerConfig,
	jobsSvc *jobs.Service,
	q queue.ThumbnailQueue,
	startedAt time.Time,
) http.Handler {
	if startedAt.IsZero() {
		startedAt = time.Now()
	}

	jobsHandler := &thumbnailJobsHandler{
		cfg:     cfg,
		jobsSvc: jobsSvc,
	}
	health := &healthHandler{
		queue:     q,
		startedAt: startedAt,
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("recovered from HTTP handler panic")
				writeJSON(w, http.StatusInternalServerError, contract.ErrorBody{
					StatusCode: http.StatusInternalServerError,
					Code:       "INTERNAL_ERROR",
					Message:    "Internal server error",
				})
			}
		}()

		switch r.URL.Path {
		case batchPath:
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				writeJSON(w, http.StatusMethodNotAllowed, contract.ErrorBody{
					StatusCode: http.StatusMethodNotAllowed,
					Code:       "METHOD_NOT_ALLOWED",
					Message:    "Request failed",
				})
				return
			}
			jobsHandler.handleAcceptBatch(w, r)
		case healthLivePath:
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", http.MethodGet)
				writeJSON(w, http.StatusMethodNotAllowed, contract.ErrorBody{
					StatusCode: http.StatusMethodNotAllowed,
					Code:       "METHOD_NOT_ALLOWED",
					Message:    "Request failed",
				})
				return
			}
			health.handleLive(w, r)
		case healthReadyPath:
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", http.MethodGet)
				writeJSON(w, http.StatusMethodNotAllowed, contract.ErrorBody{
					StatusCode: http.StatusMethodNotAllowed,
					Code:       "METHOD_NOT_ALLOWED",
					Message:    "Request failed",
				})
				return
			}
			health.handleReady(w, r)
		default:
			writeJSON(w, http.StatusNotFound, contract.ErrorBody{
				StatusCode: http.StatusNotFound,
				Code:       "NOT_FOUND",
				Message:    "Request failed",
			})
		}
	})
}
