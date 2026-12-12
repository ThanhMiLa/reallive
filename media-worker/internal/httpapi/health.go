package httpapi

import (
	"net/http"
	"time"

	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/queue"
)

type healthHandler struct {
	queue     queue.ThumbnailQueue
	startedAt time.Time
}

func (h *healthHandler) handleLive(w http.ResponseWriter, _ *http.Request) {
	uptime := int64(time.Since(h.startedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}

	writeJSON(w, http.StatusOK, contract.LivenessResponse{
		Status:        "ok",
		Service:       contract.ServiceName,
		UptimeSeconds: uptime,
	})
}

func (h *healthHandler) handleReady(w http.ResponseWriter, r *http.Request) {
	queueReady := h.queue != nil && h.queue.IsReady(r.Context())
	if queueReady {
		writeJSON(w, http.StatusOK, contract.ReadinessResponse{
			Status: "ready",
			Checks: contract.ReadinessChecks{
				Configuration: "ok",
				Queue: contract.QueueHealthCheck{
					Status: "up",
				},
			},
		})
		return
	}

	reason := "redis_unavailable"
	if h.queue != nil && h.queue.IsStopping() {
		reason = "shutting_down"
	}

	writeJSON(w, http.StatusServiceUnavailable, contract.ReadinessResponse{
		Status: "not_ready",
		Checks: contract.ReadinessChecks{
			Configuration: "ok",
			Queue: contract.QueueHealthCheck{
				Status: "down",
				Reason: reason,
			},
		},
	})
}
