package jobs

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/queue"
)

type stubQueue struct {
	enqueueFn func(ctx context.Context, jobs []contract.ThumbnailJobInput) (contract.ThumbnailBatchAcceptedResponse, error)
}

func (s *stubQueue) Start() error                 { return nil }
func (s *stubQueue) IsReady(context.Context) bool { return true }
func (s *stubQueue) IsStopping() bool             { return false }
func (s *stubQueue) EnqueueBatch(
	ctx context.Context,
	jobs []contract.ThumbnailJobInput,
) (contract.ThumbnailBatchAcceptedResponse, error) {
	return s.enqueueFn(ctx, jobs)
}
func (s *stubQueue) Shutdown(context.Context) error { return nil }

func testWorkerConfig(t *testing.T, maxBatch int) config.WorkerConfig {
	t.Helper()
	cfg, err := config.LoadWorkerConfig(map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": "http://media-server:8888",
		"MEDIA_WORKER_MAX_BATCH_SIZE":    "2",
	})
	require.NoError(t, err)
	cfg.HTTP.MaxBatchSize = maxBatch
	return cfg
}

func validJob(jobID, sessionID string) contract.ThumbnailJobInput {
	return contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   "http://media-server:8888/live/" + sessionID + "/index.m3u8",
		ReadToken:     "synthetic-token",
		ReadExpiresAt: "2030-01-15T10:05:00Z",
		JobDeadlineAt: "2030-01-15T10:04:00Z",
	}
}

func TestServiceAcceptBatch(t *testing.T) {
	t.Run("rejects batch exceeding MaxBatchSize before URL checks", func(t *testing.T) {
		svc := NewService(testWorkerConfig(t, 1), &stubQueue{})
		_, err := svc.AcceptBatch(context.Background(), []contract.ThumbnailJobInput{
			validJob("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"),
			{
				JobID:       "33333333-3333-4333-8333-333333333333",
				SessionID:   "44444444-4444-4444-8444-444444444444",
				PlaybackURL: "http://evil.example/live/44444444-4444-4444-8444-444444444444/index.m3u8",
			},
		})
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
		assert.Equal(t, "BATCH_TOO_LARGE", apiErr.Code)
		assert.Equal(t, "Batch exceeds the maximum of 1 jobs", apiErr.Message)
	})

	t.Run("rejects invalid playback URL with index detail", func(t *testing.T) {
		svc := NewService(testWorkerConfig(t, 5), &stubQueue{})
		bad := validJob("33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444")
		bad.PlaybackURL = "http://evil.example:8888/live/44444444-4444-4444-8444-444444444444/index.m3u8"

		_, err := svc.AcceptBatch(context.Background(), []contract.ThumbnailJobInput{
			validJob("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"),
			bad,
		})
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
		assert.Equal(t, "INVALID_PLAYBACK_URL", apiErr.Code)
		assert.Equal(t, "playbackUrl is not allowed", apiErr.Message)
		assert.Equal(t, []string{
			"jobs.1.playbackUrl: must match the configured HLS edge base URL and /live/{sessionId}/index.m3u8",
		}, apiErr.Details)
	})

	t.Run("maps ErrQueueUnavailable to 503 QUEUE_UNAVAILABLE", func(t *testing.T) {
		svc := NewService(testWorkerConfig(t, 5), &stubQueue{
			enqueueFn: func(context.Context, []contract.ThumbnailJobInput) (contract.ThumbnailBatchAcceptedResponse, error) {
				return contract.ThumbnailBatchAcceptedResponse{}, queue.ErrQueueUnavailable
			},
		})
		_, err := svc.AcceptBatch(context.Background(), []contract.ThumbnailJobInput{
			validJob("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"),
		})
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
		assert.Equal(t, "QUEUE_UNAVAILABLE", apiErr.Code)
		assert.Equal(t, "Thumbnail queue is not available", apiErr.Message)
	})

	t.Run("passes through unexpected queue errors", func(t *testing.T) {
		boom := errors.New("unexpected")
		svc := NewService(testWorkerConfig(t, 5), &stubQueue{
			enqueueFn: func(context.Context, []contract.ThumbnailJobInput) (contract.ThumbnailBatchAcceptedResponse, error) {
				return contract.ThumbnailBatchAcceptedResponse{}, boom
			},
		})
		_, err := svc.AcceptBatch(context.Background(), []contract.ThumbnailJobInput{
			validJob("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"),
		})
		assert.ErrorIs(t, err, boom)
	})

	t.Run("normalizes nil response slices to empty slices", func(t *testing.T) {
		svc := NewService(testWorkerConfig(t, 5), &stubQueue{
			enqueueFn: func(context.Context, []contract.ThumbnailJobInput) (contract.ThumbnailBatchAcceptedResponse, error) {
				return contract.ThumbnailBatchAcceptedResponse{}, nil
			},
		})
		resp, err := svc.AcceptBatch(context.Background(), []contract.ThumbnailJobInput{
			validJob("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"),
		})
		require.NoError(t, err)
		assert.NotNil(t, resp.AcceptedJobIDs)
		assert.NotNil(t, resp.RejectedJobs)
	})
}
