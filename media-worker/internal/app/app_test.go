package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/app"
	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/queue"
)

type controllableQueue struct {
	startErr        error
	stopping        atomic.Bool
	ready           atomic.Bool
	shutdownEntered chan struct{}
	releaseShutdown chan struct{}
}

func (q *controllableQueue) Start() error {
	if q.startErr != nil {
		return q.startErr
	}
	q.ready.Store(true)
	return nil
}

func (q *controllableQueue) IsReady(context.Context) bool {
	return !q.stopping.Load() && q.ready.Load()
}

func (q *controllableQueue) IsStopping() bool {
	return q.stopping.Load()
}

func (q *controllableQueue) EnqueueBatch(
	context.Context,
	[]contract.ThumbnailJobInput,
) (contract.ThumbnailBatchAcceptedResponse, error) {
	if q.stopping.Load() {
		return contract.ThumbnailBatchAcceptedResponse{}, queue.ErrQueueUnavailable
	}
	return contract.NewThumbnailBatchAcceptedResponse(), nil
}

func (q *controllableQueue) Shutdown(context.Context) error {
	q.stopping.Store(true)
	if q.shutdownEntered != nil {
		close(q.shutdownEntered)
	}
	if q.releaseShutdown != nil {
		<-q.releaseShutdown
	}
	return nil
}

func TestAppLifecycleWithUnavailableQueue(t *testing.T) {
	cfg, err := config.LoadWorkerConfig(map[string]string{
		"NODE_ENV":                       "test",
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": "http://media-edge:8888",
	})
	require.NoError(t, err)

	application, err := app.NewWithQueue(cfg, queue.NewUnavailableQueue())
	require.NoError(t, err)

	require.NoError(t, application.Start("127.0.0.1:0"))
	t.Cleanup(func() {
		_ = application.Shutdown(context.Background())
	})

	baseURL := "http://" + application.Addr()

	liveResp, err := http.Get(baseURL + "/health/live")
	require.NoError(t, err)
	defer liveResp.Body.Close()
	assert.Equal(t, http.StatusOK, liveResp.StatusCode)

	var liveBody contract.LivenessResponse
	require.NoError(t, json.NewDecoder(liveResp.Body).Decode(&liveBody))
	assert.Equal(t, "ok", liveBody.Status)
	assert.Equal(t, "media-worker", liveBody.Service)

	readyResp, err := http.Get(baseURL + "/health/ready")
	require.NoError(t, err)
	defer readyResp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, readyResp.StatusCode)

	// Calling Shutdown twice must remain idempotent and error-free.
	require.NoError(t, application.Shutdown(context.Background()))
	require.NoError(t, application.Shutdown(context.Background()))
}

func TestAppGracefulShutdownTransitionsReadinessToShuttingDown(t *testing.T) {
	cfg, err := config.LoadWorkerConfig(map[string]string{
		"NODE_ENV":                       "test",
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": "http://media-edge:8888",
	})
	require.NoError(t, err)

	q := &controllableQueue{
		shutdownEntered: make(chan struct{}),
		releaseShutdown: make(chan struct{}),
	}
	application, err := app.NewWithQueue(cfg, q)
	require.NoError(t, err)
	require.NoError(t, application.Start("127.0.0.1:0"))

	// Ready before shutdown
	recBefore := httptest.NewRecorder()
	application.Handler().ServeHTTP(recBefore, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	assert.Equal(t, http.StatusOK, recBefore.Code)

	// Begin shutdown and observe shutting_down readiness state while shutdown is in progress
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- application.Shutdown(context.Background())
	}()

	select {
	case <-q.shutdownEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for queue shutdown to begin")
	}

	recDuring := httptest.NewRecorder()
	application.Handler().ServeHTTP(recDuring, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	assert.Equal(t, http.StatusServiceUnavailable, recDuring.Code)

	var readiness contract.ReadinessResponse
	require.NoError(t, json.Unmarshal(recDuring.Body.Bytes(), &readiness))
	assert.Equal(t, "not_ready", readiness.Status)
	assert.Equal(t, "down", readiness.Checks.Queue.Status)
	assert.Equal(t, "shutting_down", readiness.Checks.Queue.Reason)

	close(q.releaseShutdown)
	require.NoError(t, <-shutdownDone)
}

func TestAppStartErrors(t *testing.T) {
	cfg, err := config.LoadWorkerConfig(map[string]string{
		"NODE_ENV":                       "test",
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": "http://media-edge:8888",
	})
	require.NoError(t, err)

	t.Run("propagates queue start error", func(t *testing.T) {
		q := &controllableQueue{startErr: errors.New("start failed")}
		application, err := app.NewWithQueue(cfg, q)
		require.NoError(t, err)
		assert.ErrorContains(t, application.Start("127.0.0.1:0"), "start failed")
	})

	t.Run("shuts down queue when TCP listen fails", func(t *testing.T) {
		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer occupied.Close()

		q := &controllableQueue{}
		application, err := app.NewWithQueue(cfg, q)
		require.NoError(t, err)
		assert.Error(t, application.Start(occupied.Addr().String()))
		assert.True(t, q.IsStopping())
	})
}
