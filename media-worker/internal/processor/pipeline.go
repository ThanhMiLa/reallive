package processor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"reallive/media-worker/internal/callback"
	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

var (
	ErrPipelineAborted        = errors.New("PIPELINE_ABORTED")
	ErrInvalidStoredThumbnail = errors.New("INVALID_STORED_THUMBNAIL")
	ErrJobDeadlineExpired     = errors.New("JOB_DEADLINE_EXPIRED")
)

var _ ThumbnailProcessor = (*PipelineProcessor)(nil)

type PipelineProcessor struct {
	cfg   config.WorkerConfig
	image *ImageService
	cb    callback.ThumbnailCallbackClient
}

func NewPipelineProcessor(
	cfg config.WorkerConfig,
	image *ImageService,
	cb callback.ThumbnailCallbackClient,
) *PipelineProcessor {
	return &PipelineProcessor{
		cfg:   cfg,
		image: image,
		cb:    cb,
	}
}

func (p *PipelineProcessor) Process(ctx context.Context, job contract.ThumbnailJobInput) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ErrPipelineAborted
	}

	stored, err := p.image.Create(ctx, job)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ErrPipelineAborted
	}

	expectedKey := fmt.Sprintf("livestream-thumbnails/%s/%s.jpg", job.SessionID, job.JobID)
	if stored.ObjectKey != expectedKey {
		return ErrInvalidStoredThumbnail
	}

	deadline, err := time.Parse(time.RFC3339Nano, job.JobDeadlineAt)
	if err != nil {
		return ErrJobDeadlineExpired
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return ErrJobDeadlineExpired
	}

	result := contract.ThumbnailResult{
		JobID:       job.JobID,
		SessionID:   job.SessionID,
		ObjectKey:   stored.ObjectKey,
		ContentType: stored.ContentType,
		SizeBytes:   stored.SizeBytes,
		Width:       stored.Width,
		Height:      stored.Height,
	}

	timeout := time.Duration(p.cfg.Timeouts.CallbackMs) * time.Millisecond
	if remaining < timeout {
		timeout = remaining
	}

	resp, err := p.cb.Send(ctx, result, callback.SendOptions{Timeout: timeout})
	if err != nil {
		code := "CALLBACK_FAILED"
		if strings.HasPrefix(err.Error(), "CALLBACK_") {
			code = err.Error()
		}
		slog.Warn("Thumbnail job callback failed", "jobId", job.JobID, "code", code)
		return err
	}

	slog.Info("Thumbnail job callback completed", "jobId", job.JobID, "outcome", resp.Outcome)
	return nil
}
