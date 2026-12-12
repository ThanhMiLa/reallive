package processor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/callback"
	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/ffmpeg"
	"reallive/media-worker/internal/storage"
)

type stubCallbackCall struct {
	result contract.ThumbnailResult
	opts   callback.SendOptions
}

type stubCallbackClient struct {
	sendFn func(ctx context.Context, result contract.ThumbnailResult, opts callback.SendOptions) (contract.ThumbnailCallbackResponse, error)
	calls  []stubCallbackCall
}

func (c *stubCallbackClient) Send(
	ctx context.Context,
	result contract.ThumbnailResult,
	opts callback.SendOptions,
) (contract.ThumbnailCallbackResponse, error) {
	c.calls = append(c.calls, stubCallbackCall{result: result, opts: opts})
	return c.sendFn(ctx, result, opts)
}

func (c *stubCallbackClient) Shutdown(context.Context) error {
	return nil
}

func defaultTestConfig(t *testing.T) config.WorkerConfig {
	t.Helper()
	cfg, err := config.LoadWorkerConfig(map[string]string{})
	require.NoError(t, err)
	return cfg
}

func validStoredForJob(job contract.ThumbnailJobInput) storage.StoredThumbnail {
	return storage.StoredThumbnail{
		ObjectKey:   "livestream-thumbnails/" + job.SessionID + "/" + job.JobID + ".jpg",
		ContentType: contract.ContentTypeJPEG,
		SizeBytes:   48210,
		Width:       640,
		Height:      360,
	}
}

func TestPipelineProcessor_CapturesUploadsAndSendsExactCallbackPayload(t *testing.T) {
	job := sampleJobInput(2 * time.Minute)
	stored := validStoredForJob(job)

	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			return sampleCapturedThumbnail(), nil
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			return stored, nil
		},
	}
	cb := &stubCallbackClient{
		sendFn: func(context.Context, contract.ThumbnailResult, callback.SendOptions) (contract.ThumbnailCallbackResponse, error) {
			return contract.ThumbnailCallbackResponse{Outcome: contract.OutcomeApplied}, nil
		},
	}

	proc := NewPipelineProcessor(defaultTestConfig(t), NewImageService(capture, store), cb)
	require.NoError(t, proc.Process(context.Background(), job))

	require.Len(t, cb.calls, 1)
	assert.Equal(t, contract.ThumbnailResult{
		JobID:       job.JobID,
		SessionID:   job.SessionID,
		ObjectKey:   stored.ObjectKey,
		ContentType: contract.ContentTypeJPEG,
		SizeBytes:   48210,
		Width:       640,
		Height:      360,
	}, cb.calls[0].result)
	assert.Greater(t, cb.calls[0].opts.Timeout, time.Duration(0))
	assert.LessOrEqual(t, cb.calls[0].opts.Timeout, 5*time.Second)
}

func TestPipelineProcessor_TreatsIgnoredAsCompleted(t *testing.T) {
	job := sampleJobInput(2 * time.Minute)
	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			return sampleCapturedThumbnail(), nil
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			return validStoredForJob(job), nil
		},
	}
	cb := &stubCallbackClient{
		sendFn: func(context.Context, contract.ThumbnailResult, callback.SendOptions) (contract.ThumbnailCallbackResponse, error) {
			return contract.ThumbnailCallbackResponse{Outcome: contract.OutcomeIgnored}, nil
		},
	}

	proc := NewPipelineProcessor(defaultTestConfig(t), NewImageService(capture, store), cb)
	require.NoError(t, proc.Process(context.Background(), job))
	assert.Len(t, cb.calls, 1)
}

func TestPipelineProcessor_DoesNotCallBackAfterCaptureOrUploadFailure(t *testing.T) {
	t.Run("capture failure", func(t *testing.T) {
		job := sampleJobInput(2 * time.Minute)
		capture := &stubCaptureService{
			captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
				return ffmpeg.CapturedThumbnail{}, ffmpeg.ErrCaptureTimeout
			},
		}
		store := &stubStorage{}
		cb := &stubCallbackClient{}

		proc := NewPipelineProcessor(defaultTestConfig(t), NewImageService(capture, store), cb)
		err := proc.Process(context.Background(), job)
		require.ErrorIs(t, err, ffmpeg.ErrCaptureTimeout)
		assert.Empty(t, cb.calls)
	})

	t.Run("upload failure", func(t *testing.T) {
		job := sampleJobInput(2 * time.Minute)
		capture := &stubCaptureService{
			captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
				return sampleCapturedThumbnail(), nil
			},
		}
		store := &stubStorage{
			uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
				return storage.StoredThumbnail{}, storage.ErrR2UploadFailed
			},
		}
		cb := &stubCallbackClient{}

		proc := NewPipelineProcessor(defaultTestConfig(t), NewImageService(capture, store), cb)
		err := proc.Process(context.Background(), job)
		require.ErrorIs(t, err, storage.ErrR2UploadFailed)
		assert.Empty(t, cb.calls)
	})
}

func TestPipelineProcessor_RejectsInvalidStoredObjectKey(t *testing.T) {
	job := sampleJobInput(2 * time.Minute)
	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			return sampleCapturedThumbnail(), nil
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			bad := validStoredForJob(job)
			bad.ObjectKey = "livestream-thumbnails/wrong/key.jpg"
			return bad, nil
		},
	}
	cb := &stubCallbackClient{}

	proc := NewPipelineProcessor(defaultTestConfig(t), NewImageService(capture, store), cb)
	err := proc.Process(context.Background(), job)
	require.ErrorIs(t, err, ErrInvalidStoredThumbnail)
	assert.Empty(t, cb.calls)
}

func TestPipelineProcessor_DoesNotCallBackWhenDeadlineExpiresDuringUpload(t *testing.T) {
	job := sampleJobInput(40 * time.Millisecond)
	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			return sampleCapturedThumbnail(), nil
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			time.Sleep(70 * time.Millisecond)
			return validStoredForJob(job), nil
		},
	}
	cb := &stubCallbackClient{}

	proc := NewPipelineProcessor(defaultTestConfig(t), NewImageService(capture, store), cb)
	err := proc.Process(context.Background(), job)
	require.ErrorIs(t, err, ErrJobDeadlineExpired)
	assert.Empty(t, cb.calls)
}

func TestPipelineProcessor_CapsCallbackTimeoutByRemainingJobTime(t *testing.T) {
	job := sampleJobInput(1500 * time.Millisecond)
	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			return sampleCapturedThumbnail(), nil
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			return validStoredForJob(job), nil
		},
	}
	cb := &stubCallbackClient{
		sendFn: func(context.Context, contract.ThumbnailResult, callback.SendOptions) (contract.ThumbnailCallbackResponse, error) {
			return contract.ThumbnailCallbackResponse{Outcome: contract.OutcomeApplied}, nil
		},
	}

	proc := NewPipelineProcessor(defaultTestConfig(t), NewImageService(capture, store), cb)
	require.NoError(t, proc.Process(context.Background(), job))
	require.Len(t, cb.calls, 1)
	assert.Greater(t, cb.calls[0].opts.Timeout, time.Duration(0))
	assert.LessOrEqual(t, cb.calls[0].opts.Timeout, 1500*time.Millisecond)
}

func TestPipelineProcessor_PropagatesCallbackFailureWithoutRetrying(t *testing.T) {
	job := sampleJobInput(2 * time.Minute)
	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			return sampleCapturedThumbnail(), nil
		},
	}
	store := &stubStorage{
		uploadFn: func(context.Context, storage.UploadThumbnailRequest) (storage.StoredThumbnail, error) {
			return validStoredForJob(job), nil
		},
	}
	cb := &stubCallbackClient{
		sendFn: func(context.Context, contract.ThumbnailResult, callback.SendOptions) (contract.ThumbnailCallbackResponse, error) {
			return contract.ThumbnailCallbackResponse{}, callback.ErrCallbackTimeout
		},
	}

	proc := NewPipelineProcessor(defaultTestConfig(t), NewImageService(capture, store), cb)
	err := proc.Process(context.Background(), job)
	require.ErrorIs(t, err, callback.ErrCallbackTimeout)
	assert.Len(t, cb.calls, 1)
}

func TestPipelineProcessor_AbortsBeforeCaptureWhenContextAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	captureCalled := false
	capture := &stubCaptureService{
		captureFn: func(context.Context, contract.ThumbnailJobInput) (ffmpeg.CapturedThumbnail, error) {
			captureCalled = true
			return sampleCapturedThumbnail(), nil
		},
	}
	store := &stubStorage{}
	cb := &stubCallbackClient{}

	proc := NewPipelineProcessor(defaultTestConfig(t), NewImageService(capture, store), cb)
	err := proc.Process(ctx, sampleJobInput(2*time.Minute))
	require.ErrorIs(t, err, ErrPipelineAborted)
	assert.False(t, captureCalled)
	assert.Empty(t, cb.calls)
}
