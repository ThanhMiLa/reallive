package processor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/ffmpeg"
	"reallive/media-worker/internal/storage"
)

type stubCaptureService struct {
	captureFn func(ctx context.Context, job contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error)
	releaseFn func(image ffmpeg.CapturedThumbnail) error
	released  []ffmpeg.CapturedThumbnail
}

func (s *stubCaptureService) Capture(ctx context.Context, job contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
	return s.captureFn(ctx, job)
}

func (s *stubCaptureService) Release(image ffmpeg.CapturedThumbnail) error {
	s.released = append(s.released, image)
	if s.releaseFn != nil {
		return s.releaseFn(image)
	}
	return nil
}

type stubStorage struct {
	uploadFn func(ctx context.Context, req storage.UploadThumbnailRequest) (storage.StoredThumbnail, error)
	requests []storage.UploadThumbnailRequest
}

func (s *stubStorage) Upload(ctx context.Context, req storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
	s.requests = append(s.requests, req)
	return s.uploadFn(ctx, req)
}

func (s *stubStorage) Shutdown(context.Context) error {
	return nil
}

func sampleCapturedThumbnail() ffmpeg.CapturedThumbnail {
	return ffmpeg.CapturedThumbnail{
		ExtractedThumbnail: ffmpeg.ExtractedThumbnail{
			FilePath:    "/tmp/a/thumbnail.jpg",
			Width:       640,
			Height:      360,
			SizeBytes:   123,
			ContentType: contract.ContentTypeJPEG,
		},
		Directory: "/tmp/a",
	}
}

func sampleJobInput(deadlineOffset time.Duration) contract.ThumbnailJobInput {
	sessionID := uuid.NewString()
	now := time.Now().UTC()
	return contract.ThumbnailJobInput{
		JobID:         uuid.NewString(),
		SessionID:     sessionID,
		PlaybackURL:   "http://media-edge:8888/live/" + sessionID + "/index.m3u8",
		ReadToken:     "test-token",
		ReadExpiresAt: now.Add(2 * time.Minute).Format(time.RFC3339Nano),
		JobDeadlineAt: now.Add(deadlineOffset).Format(time.RFC3339Nano),
	}
}

func TestImageService_ReturnsUploadResultWhenCleanupFails(t *testing.T) {
	captured := sampleCapturedThumbnail()
	job := sampleJobInput(time.Minute)
	expected := storage.StoredThumbnail{
		ObjectKey:   "livestream-thumbnails/" + job.SessionID + "/" + job.JobID + ".jpg",
		ContentType: contract.ContentTypeJPEG,
		SizeBytes:   123,
		Width:       640,
		Height:      360,
	}

	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			return captured, nil
		},
		releaseFn: func(ffmpeg.CapturedThumbnail) error {
			return errors.New("cleanup failed")
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			return expected, nil
		},
	}

	service := NewImageService(capture, store)
	got, err := service.Create(context.Background(), job)
	require.NoError(t, err)
	assert.Equal(t, expected, got)
	require.Len(t, capture.released, 1)
	assert.Equal(t, captured, capture.released[0])
	require.Len(t, store.requests, 1)
	assert.Greater(t, store.requests[0].Timeout, time.Duration(0))
	assert.LessOrEqual(t, store.requests[0].Timeout, time.Minute)
}

func TestImageService_PreservesUploadErrorAndReleasesFile(t *testing.T) {
	captured := sampleCapturedThumbnail()
	job := sampleJobInput(time.Minute)
	uploadErr := errors.New("upload failed")

	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			return captured, nil
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			return storage.StoredThumbnail{}, uploadErr
		},
	}

	service := NewImageService(capture, store)
	_, err := service.Create(context.Background(), job)
	require.ErrorIs(t, err, uploadErr)
	require.Len(t, capture.released, 1)
	assert.Equal(t, captured, capture.released[0])
}

func TestImageService_AbortsAndReleasesWhenContextCancelledAfterCapture(t *testing.T) {
	captured := sampleCapturedThumbnail()
	job := sampleJobInput(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())

	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			cancel()
			return captured, nil
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			t.Fatal("upload should not be called after cancellation")
			return storage.StoredThumbnail{}, nil
		},
	}

	service := NewImageService(capture, store)
	_, err := service.Create(ctx, job)
	require.ErrorIs(t, err, storage.ErrUploadAborted)
	require.Len(t, capture.released, 1)
	assert.Empty(t, store.requests)
}

func TestImageService_TimesOutAndReleasesWhenDeadlineExpiredBeforeUpload(t *testing.T) {
	captured := sampleCapturedThumbnail()
	job := sampleJobInput(-time.Second)

	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			return captured, nil
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			t.Fatal("upload should not be called after deadline")
			return storage.StoredThumbnail{}, nil
		},
	}

	service := NewImageService(capture, store)
	_, err := service.Create(context.Background(), job)
	require.ErrorIs(t, err, storage.ErrUploadTimeout)
	require.Len(t, capture.released, 1)
	assert.Empty(t, store.requests)
}
