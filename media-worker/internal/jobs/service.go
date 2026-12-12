package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/queue"
)

// APIError represents an application-level HTTP error returned by the jobs service.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	Details    []string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.StatusCode, e.Code, e.Message)
}

func (e *APIError) ErrorBody() contract.ErrorBody {
	return contract.ErrorBody{
		StatusCode: e.StatusCode,
		Code:       e.Code,
		Message:    e.Message,
		Details:    e.Details,
	}
}

type Service struct {
	cfg   config.WorkerConfig
	queue queue.ThumbnailQueue
}

func NewService(cfg config.WorkerConfig, q queue.ThumbnailQueue) *Service {
	return &Service{
		cfg:   cfg,
		queue: q,
	}
}

func (s *Service) AcceptBatch(
	ctx context.Context,
	jobs []contract.ThumbnailJobInput,
) (contract.ThumbnailBatchAcceptedResponse, error) {
	if len(jobs) > s.cfg.HTTP.MaxBatchSize {
		return contract.ThumbnailBatchAcceptedResponse{}, &APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "BATCH_TOO_LARGE",
			Message:    fmt.Sprintf("Batch exceeds the maximum of %d jobs", s.cfg.HTTP.MaxBatchSize),
		}
	}

	for index, job := range jobs {
		if !IsAllowedMediamtxPlaybackURL(job.PlaybackURL, job.SessionID, s.cfg.HTTP.HLSEdgeBaseURL) {
			return contract.ThumbnailBatchAcceptedResponse{}, &APIError{
				StatusCode: http.StatusBadRequest,
				Code:       "INVALID_PLAYBACK_URL",
				Message:    "playbackUrl is not allowed",
				Details: []string{
					fmt.Sprintf(
						"jobs.%d.playbackUrl: must match the configured HLS edge base URL and /live/{sessionId}/index.m3u8",
						index,
					),
				},
			}
		}
	}

	if s.queue == nil {
		return contract.ThumbnailBatchAcceptedResponse{}, &APIError{
			StatusCode: http.StatusServiceUnavailable,
			Code:       "QUEUE_UNAVAILABLE",
			Message:    "Thumbnail queue is not available",
		}
	}

	resp, err := s.queue.EnqueueBatch(ctx, jobs)
	if err != nil {
		if errors.Is(err, queue.ErrQueueUnavailable) {
			return contract.ThumbnailBatchAcceptedResponse{}, &APIError{
				StatusCode: http.StatusServiceUnavailable,
				Code:       "QUEUE_UNAVAILABLE",
				Message:    "Thumbnail queue is not available",
			}
		}
		return contract.ThumbnailBatchAcceptedResponse{}, err
	}

	if resp.AcceptedJobIDs == nil {
		resp.AcceptedJobIDs = make([]string, 0)
	}
	if resp.RejectedJobs == nil {
		resp.RejectedJobs = make([]contract.RejectedThumbnailJob, 0)
	}
	return resp, nil
}
