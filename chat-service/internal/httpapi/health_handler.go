package httpapi

import (
	"context"
	"net/http"
	"sync"
	"time"

	"reallive/chat-service/internal/apperror"
)

const readyDBTimeout = 2 * time.Second

// DatabaseChecker verifies MongoDB replica-set and index readiness.
type DatabaseChecker interface {
	Ready(ctx context.Context) error
}

// RedisPinger verifies Redis reachability.
type RedisPinger interface {
	Ping(ctx context.Context) error
}

type healthResponse struct {
	Status string `json:"status"`
}

// NewLiveHandler constructs the liveness probe handler for GET /internal/health/live.
func NewLiveHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, healthResponse{Status: "up"})
	}
}

// NewReadyHandler constructs the readiness probe handler for GET /internal/health/ready.
func NewReadyHandler(db DatabaseChecker, redis RedisPinger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var (
			dbErr, redisErr error
			wg              sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			dbCtx, cancel := context.WithTimeout(r.Context(), readyDBTimeout)
			defer cancel()
			dbErr = db.Ready(dbCtx)
		}()
		go func() {
			defer wg.Done()
			redisErr = redis.Ping(r.Context())
		}()
		wg.Wait()

		if dbErr != nil || redisErr != nil {
			WriteProblem(w, apperror.Unavailable())
			return
		}
		writeJSON(w, http.StatusOK, healthResponse{Status: "up"})
	}
}
