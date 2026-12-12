package queue

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

type stubProcessor struct {
	fn func(ctx context.Context, job contract.ThumbnailJobInput) error
}

func (p *stubProcessor) Process(ctx context.Context, job contract.ThumbnailJobInput) error {
	if p.fn != nil {
		return p.fn(ctx, job)
	}
	return nil
}

func testQueueConfig(t *testing.T, overrides map[string]string) config.WorkerConfig {
	t.Helper()
	env := map[string]string{
		"REDIS_HOST":                    "127.0.0.1",
		"REDIS_PORT":                    "6379",
		"MEDIA_WORKER_QUEUE_PREFIX":     "media-worker:thumbnail-unit",
		"MEDIA_WORKER_MAX_PENDING_JOBS": "2",
		"MEDIA_WORKER_BATCH_TIMEOUT_MS": "500",
	}
	for k, v := range overrides {
		env[k] = v
	}
	cfg, err := config.LoadWorkerConfig(env)
	require.NoError(t, err)
	return cfg
}

func makeTestJob(id string, readExpiresAt, jobDeadlineAt time.Time) contract.ThumbnailJobInput {
	if id == "" {
		id = uuid.NewString()
	}
	sessionID := uuid.NewString()
	return contract.ThumbnailJobInput{
		JobID:         id,
		SessionID:     sessionID,
		PlaybackURL:   "http://media-edge:8888/live/" + sessionID + "/index.m3u8",
		ReadToken:     "unit-test-synthetic-token",
		ReadExpiresAt: readExpiresAt.UTC().Format(time.RFC3339Nano),
		JobDeadlineAt: jobDeadlineAt.UTC().Format(time.RFC3339Nano),
	}
}

func TestUnavailableQueue(t *testing.T) {
	q := NewUnavailableQueue()
	require.NoError(t, q.Start())
	assert.False(t, q.IsReady(context.Background()))
	assert.False(t, q.IsStopping())

	_, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{
		makeTestJob("", time.Now().Add(time.Minute), time.Now().Add(time.Minute)),
	})
	assert.ErrorIs(t, err, ErrQueueUnavailable)
	require.NoError(t, q.Shutdown(context.Background()))
}

func TestNewAsynqQueueFailsWithoutPipelineWhenProcessorEnabled(t *testing.T) {
	cfg := testQueueConfig(t, nil)
	cfg.Queue.ProcessorEnabled = true

	_, err := NewAsynqQueue(cfg, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no pipeline")
}

func TestAsynqQueueStartDisabledDoesNotStartServer(t *testing.T) {
	cfg := testQueueConfig(t, nil)
	q, err := NewAsynqQueue(cfg, nil)
	require.NoError(t, err)
	defer func() { _ = q.Shutdown(context.Background()) }()

	require.NoError(t, q.Start())
	q.serverMu.Lock()
	srv := q.server
	q.serverMu.Unlock()
	assert.Nil(t, srv)
}

func TestAsynqQueueIsReadyAndStopping(t *testing.T) {
	cfg := testQueueConfig(t, nil)
	q, err := NewAsynqQueue(cfg, nil)
	require.NoError(t, err)
	defer func() { _ = q.Shutdown(context.Background()) }()

	q.pingFn = func(context.Context) (string, error) {
		return "PONG", nil
	}
	assert.True(t, q.IsReady(context.Background()))

	q.pingFn = func(context.Context) (string, error) {
		return "", errors.New("dial refused")
	}
	assert.False(t, q.IsReady(context.Background()))

	q.pingFn = func(context.Context) (string, error) {
		return "PONG", nil
	}
	require.NoError(t, q.Shutdown(context.Background()))
	assert.True(t, q.IsStopping())
	assert.False(t, q.IsReady(context.Background()))
}

func TestAsynqQueueEnqueueBatchBehavior(t *testing.T) {
	future := time.Now().Add(2 * time.Minute)

	t.Run("deduplicates within batch and accepts existing task even when queue is full", func(t *testing.T) {
		cfg := testQueueConfig(t, map[string]string{
			"MEDIA_WORKER_MAX_PENDING_JOBS": "1",
		})
		q, err := NewAsynqQueue(cfg, nil)
		require.NoError(t, err)
		defer func() { _ = q.Shutdown(context.Background()) }()

		existing := makeTestJob("", future, future)
		fresh := makeTestJob("", future, future)
		enqueuedCount := 0

		q.getTaskInfoFn = func(_ string, taskID string) (*asynq.TaskInfo, error) {
			if taskID == existing.JobID {
				return &asynq.TaskInfo{ID: taskID, State: asynq.TaskStatePending}, nil
			}
			return nil, asynq.ErrTaskNotFound
		}
		q.getQueueInfoFn = func(string) (*asynq.QueueInfo, error) {
			return &asynq.QueueInfo{Pending: 1}, nil
		}
		q.enqueueFn = func(context.Context, *asynq.Task, ...asynq.Option) (*asynq.TaskInfo, error) {
			enqueuedCount++
			return &asynq.TaskInfo{}, nil
		}

		resp, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{existing, existing, fresh})
		require.NoError(t, err)
		assert.Equal(t, []string{existing.JobID}, resp.AcceptedJobIDs)
		assert.Equal(t, []contract.RejectedThumbnailJob{
			{JobID: fresh.JobID, Reason: contract.RejectionReasonQueueFull},
		}, resp.RejectedJobs)
		assert.Zero(t, enqueuedCount)
	})

	t.Run("treats queue not found as zero pending and handles ErrTaskIDConflict as accepted", func(t *testing.T) {
		cfg := testQueueConfig(t, nil)
		q, err := NewAsynqQueue(cfg, nil)
		require.NoError(t, err)
		defer func() { _ = q.Shutdown(context.Background()) }()

		a := makeTestJob("", future, future)
		b := makeTestJob("", future, future)

		q.getTaskInfoFn = func(string, string) (*asynq.TaskInfo, error) {
			return nil, asynq.ErrQueueNotFound
		}
		q.getQueueInfoFn = func(qname string) (*asynq.QueueInfo, error) {
			return nil, errors.New(`rdb.CurrentStats: queue "` + qname + `" does not exist`)
		}
		calls := 0
		q.enqueueFn = func(_ context.Context, _ *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
			calls++
			if calls == 2 {
				return nil, asynq.ErrTaskIDConflict
			}
			return &asynq.TaskInfo{}, nil
		}

		resp, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{a, b})
		require.NoError(t, err)
		assert.Equal(t, []string{a.JobID, b.JobID}, resp.AcceptedJobIDs)
		assert.Empty(t, resp.RejectedJobs)
	})

	t.Run("returns ErrQueueUnavailable on Redis failure or batch timeout", func(t *testing.T) {
		cfg := testQueueConfig(t, map[string]string{
			"MEDIA_WORKER_BATCH_TIMEOUT_MS": "50",
		})
		q, err := NewAsynqQueue(cfg, nil)
		require.NoError(t, err)
		defer func() { _ = q.Shutdown(context.Background()) }()

		q.getTaskInfoFn = func(string, string) (*asynq.TaskInfo, error) {
			return nil, errors.New("connection reset by peer")
		}
		_, err = q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{makeTestJob("", future, future)})
		assert.ErrorIs(t, err, ErrQueueUnavailable)

		release := make(chan struct{})
		q.getTaskInfoFn = func(string, string) (*asynq.TaskInfo, error) {
			<-release
			return nil, asynq.ErrTaskNotFound
		}
		_, err = q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{makeTestJob("", future, future)})
		close(release)
		assert.ErrorIs(t, err, ErrQueueUnavailable)
	})
}

func TestAsynqQueueHandleTaskSemantics(t *testing.T) {
	now := time.Date(2030, 1, 15, 10, 0, 0, 0, time.UTC)

	newConsumerQueue := func(t *testing.T, proc *stubProcessor) *AsynqQueue {
		t.Helper()
		cfg := testQueueConfig(t, nil)
		cfg.Queue.ProcessorEnabled = true
		q, err := NewAsynqQueue(cfg, proc)
		require.NoError(t, err)
		q.nowFn = func() time.Time { return now }
		t.Cleanup(func() { _ = q.Shutdown(context.Background()) })
		return q
	}

	makeTask := func(t *testing.T, job contract.ThumbnailJobInput) *asynq.Task {
		t.Helper()
		raw, err := json.Marshal(job)
		require.NoError(t, err)
		return asynq.NewTask(TaskTypeGenerateThumbnail, raw)
	}

	t.Run("skips expired readToken with READ_TOKEN_EXPIRED and SkipRetry", func(t *testing.T) {
		called := false
		q := newConsumerQueue(t, &stubProcessor{
			fn: func(context.Context, contract.ThumbnailJobInput) error {
				called = true
				return nil
			},
		})

		err := q.handleTask(context.Background(), makeTask(t, makeTestJob("", now, now.Add(time.Minute))))
		require.Error(t, err)
		assert.False(t, called)
		assert.ErrorIs(t, err, asynq.SkipRetry)
		assert.Contains(t, err.Error(), "READ_TOKEN_EXPIRED")
	})

	t.Run("skips expired jobDeadline with JOB_DEADLINE_EXPIRED and SkipRetry", func(t *testing.T) {
		called := false
		q := newConsumerQueue(t, &stubProcessor{
			fn: func(context.Context, contract.ThumbnailJobInput) error {
				called = true
				return nil
			},
		})

		err := q.handleTask(context.Background(), makeTask(t, makeTestJob("", now.Add(time.Minute), now)))
		require.Error(t, err)
		assert.False(t, called)
		assert.ErrorIs(t, err, asynq.SkipRetry)
		assert.Contains(t, err.Error(), "JOB_DEADLINE_EXPIRED")
	})

	t.Run("wraps processor error into THUMBNAIL_PIPELINE_FAILED with SkipRetry without leaking secrets", func(t *testing.T) {
		q := newConsumerQueue(t, &stubProcessor{
			fn: func(context.Context, contract.ThumbnailJobInput) error {
				return errors.New("Authorization: Bearer super-secret-jwt failed")
			},
		})

		err := q.handleTask(context.Background(), makeTask(t, makeTestJob("", now.Add(time.Minute), now.Add(time.Minute))))
		require.Error(t, err)
		assert.ErrorIs(t, err, asynq.SkipRetry)
		assert.Contains(t, err.Error(), "THUMBNAIL_PIPELINE_FAILED")
		assert.NotContains(t, err.Error(), "super-secret-jwt")
	})

	t.Run("fails immediately when stopping and cancels active job on Shutdown", func(t *testing.T) {
		started := make(chan struct{})
		canceled := make(chan struct{})
		q := newConsumerQueue(t, &stubProcessor{
			fn: func(ctx context.Context, _ contract.ThumbnailJobInput) error {
				close(started)
				<-ctx.Done()
				close(canceled)
				return ctx.Err()
			},
		})

		var wg sync.WaitGroup
		wg.Add(1)
		var taskErr error
		go func() {
			defer wg.Done()
			taskErr = q.handleTask(context.Background(), makeTask(t, makeTestJob("", now.Add(time.Minute), now.Add(time.Minute))))
		}()

		<-started
		require.NoError(t, q.Shutdown(context.Background()))
		<-canceled
		wg.Wait()

		require.Error(t, taskErr)
		assert.ErrorIs(t, taskErr, asynq.SkipRetry)
		assert.Contains(t, taskErr.Error(), "THUMBNAIL_PIPELINE_FAILED")

		// Subsequent handleTask while stopping fails without invoking processor.
		err := q.handleTask(context.Background(), makeTask(t, makeTestJob("", now.Add(time.Minute), now.Add(time.Minute))))
		require.Error(t, err)
		assert.ErrorIs(t, err, asynq.SkipRetry)
		assert.Contains(t, err.Error(), "THUMBNAIL_PIPELINE_FAILED")
	})

	t.Run("rejects malformed task payload with THUMBNAIL_PIPELINE_FAILED and SkipRetry", func(t *testing.T) {
		q := newConsumerQueue(t, &stubProcessor{})
		err := q.handleTask(context.Background(), asynq.NewTask(TaskTypeGenerateThumbnail, []byte("{bad-json")))
		require.Error(t, err)
		assert.ErrorIs(t, err, asynq.SkipRetry)
		assert.Contains(t, err.Error(), "THUMBNAIL_PIPELINE_FAILED")
	})
}
