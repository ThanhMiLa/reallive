package processor

import (
	"context"
	"log/slog"
	"time"

	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/ffmpeg"
	"reallive/media-worker/internal/storage"
)

type ImageService struct {
	capture ffmpeg.CaptureService
	storage storage.ThumbnailStorage
}

func NewImageService(capture ffmpeg.CaptureService, storage storage.ThumbnailStorage) *ImageService {
	return &ImageService{
		capture: capture,
		storage: storage,
	}
}

func (s *ImageService) Create(ctx context.Context, job contract.ThumbnailJobInput) (storage.StoredThumbnail, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	captureStarted := time.Now()
	captured, err := s.capture.Capture(ctx, job)
	if err != nil {
		return storage.StoredThumbnail{}, err
	}
	slog.Info("Thumbnail job captured", "jobId", job.JobID, "captureMs", time.Since(captureStarted).Milliseconds())

	defer func() {
		if relErr := s.capture.Release(captured); relErr != nil {
			slog.Warn("Temporary cleanup failed", "jobId", job.JobID)
		}
	}()

	if ctx.Err() != nil {
		return storage.StoredThumbnail{}, storage.ErrUploadAborted
	}

	deadline, err := time.Parse(time.RFC3339Nano, job.JobDeadlineAt)
	if err != nil {
		return storage.StoredThumbnail{}, storage.ErrUploadTimeout
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return storage.StoredThumbnail{}, storage.ErrUploadTimeout
	}

	uploadStarted := time.Now()
	stored, err := s.storage.Upload(ctx, storage.UploadThumbnailRequest{
		SessionID: job.SessionID,
		JobID:     job.JobID,
		FilePath:  captured.FilePath,
		Width:     captured.Width,
		Height:    captured.Height,
		SizeBytes: captured.SizeBytes,
		Timeout:   remaining,
	})
	if err != nil {
		return storage.StoredThumbnail{}, err
	}
	slog.Info("Thumbnail job uploaded", "jobId", job.JobID, "uploadMs", time.Since(uploadStarted).Milliseconds())

	return stored, nil
}
