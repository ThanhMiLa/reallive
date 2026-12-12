//go:build integration

package queue

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

type redisContainer struct {
	container testcontainers.Container
	host      string
	port      int
}

func startRedisContainer(t *testing.T) *redisContainer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7.4-alpine",
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForListeningPort("6379/tcp").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)

	endpoint, err := c.PortEndpoint(ctx, "6379/tcp", "")
	require.NoError(t, err)
	host, portStr, err := net.SplitHostPort(endpoint)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	return &redisContainer{
		container: c,
		host:      host,
		port:      port,
	}
}

func (r *redisContainer) stop(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = r.container.Terminate(ctx)
}

func newIntegrationConfig(t *testing.T, rc *redisContainer, overrides map[string]string) config.WorkerConfig {
	t.Helper()
	env := map[string]string{
		"REDIS_HOST":                    rc.host,
		"REDIS_PORT":                    strconv.Itoa(rc.port),
		"MEDIA_WORKER_QUEUE_PREFIX":     "thumbnail-test-" + uuid.NewString(),
		"MEDIA_WORKER_MAX_PENDING_JOBS": "2",
	}
	for k, v := range overrides {
		env[k] = v
	}
	cfg, err := config.LoadWorkerConfig(env)
	require.NoError(t, err)
	return cfg
}

func newIntegrationJob(id string, expiresAt time.Time) contract.ThumbnailJobInput {
	if id == "" {
		id = uuid.NewString()
	}
	sessionID := uuid.NewString()
	ts := expiresAt.UTC().Format(time.RFC3339Nano)
	return contract.ThumbnailJobInput{
		JobID:         id,
		SessionID:     sessionID,
		PlaybackURL:   "http://media-edge:8888/live/" + sessionID + "/index.m3u8",
		ReadToken:     "test-token",
		ReadExpiresAt: ts,
		JobDeadlineAt: ts,
	}
}

func waitUntil(t *testing.T, timeout time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("condition timed out after %v", timeout)
}

func newTestInspector(t *testing.T, rc *redisContainer) *asynq.Inspector {
	t.Helper()
	insp := asynq.NewInspector(asynq.RedisClientOpt{
		Addr: net.JoinHostPort(rc.host, strconv.Itoa(rc.port)),
	})
	t.Cleanup(func() { _ = insp.Close() })
	return insp
}

func TestAsynqQueueIntegration(t *testing.T) {
	rc := startRedisContainer(t)
	t.Cleanup(func() { rc.stop(t) })

	insp := newTestInspector(t, rc)

	newProducerQueue := func(t *testing.T, overrides map[string]string) (config.WorkerConfig, *AsynqQueue) {
		t.Helper()
		cfg := newIntegrationConfig(t, rc, overrides)
		q, err := NewAsynqQueue(cfg, nil)
		require.NoError(t, err)
		require.NoError(t, q.Start())
		waitUntil(t, 10*time.Second, func() bool { return q.IsReady(context.Background()) })
		t.Cleanup(func() {
			_ = q.Shutdown(context.Background())
			_ = insp.DeleteQueue(cfg.Queue.Prefix, true)
		})
		return cfg, q
	}

	t.Run("1. retains jobs and deduplicates while full, including concurrent batches", func(t *testing.T) {
		cfg, q := newProducerQueue(t, nil)

		a := newIntegrationJob("", time.Now().Add(2*time.Minute))
		b := newIntegrationJob("", time.Now().Add(2*time.Minute))
		c := newIntegrationJob("", time.Now().Add(2*time.Minute))

		var wg sync.WaitGroup
		var first, second contract.ThumbnailBatchAcceptedResponse
		var err1, err2 error

		wg.Add(2)
		go func() {
			defer wg.Done()
			first, err1 = q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{a, a, b})
		}()
		go func() {
			defer wg.Done()
			second, err2 = q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{c})
		}()
		wg.Wait()

		require.NoError(t, err1)
		require.NoError(t, err2)

		allAccepted := append(append([]string(nil), first.AcceptedJobIDs...), second.AcceptedJobIDs...)
		allRejected := append(append([]contract.RejectedThumbnailJob(nil), first.RejectedJobs...), second.RejectedJobs...)

		assert.Len(t, allAccepted, 2, "concurrent batches must respect MaxPendingJobs=2")
		assert.Len(t, allRejected, 1)
		assert.Equal(t, contract.RejectionReasonQueueFull, allRejected[0].Reason)

		// Deduplicate an already-enqueued job while queue is full.
		existingID := allAccepted[0]
		var existingJob contract.ThumbnailJobInput
		for _, candidate := range []contract.ThumbnailJobInput{a, b, c} {
			if candidate.JobID == existingID {
				existingJob = candidate
				break
			}
		}
		dupResp, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{existingJob})
		require.NoError(t, err)
		assert.Equal(t, []string{existingID}, dupResp.AcceptedJobIDs)
		assert.Empty(t, dupResp.RejectedJobs)

		// Verify stored task payload and pending count in Redis.
		taskInfo, err := insp.GetTaskInfo(cfg.Queue.Prefix, existingID)
		require.NoError(t, err)
		var stored contract.ThumbnailJobInput
		require.NoError(t, json.Unmarshal(taskInfo.Payload, &stored))
		assert.Equal(t, existingJob, stored)

		qInfo, err := insp.GetQueueInfo(cfg.Queue.Prefix)
		require.NoError(t, err)
		assert.Equal(t, 2, qInfo.Pending)
	})

	t.Run("2. keeps jobs after service restart", func(t *testing.T) {
		cfg, q := newProducerQueue(t, nil)

		a := newIntegrationJob("", time.Now().Add(2*time.Minute))
		resp, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{a})
		require.NoError(t, err)
		assert.Equal(t, []string{a.JobID}, resp.AcceptedJobIDs)
		require.NoError(t, q.Shutdown(context.Background()))

		restarted, err := NewAsynqQueue(cfg, nil)
		require.NoError(t, err)
		require.NoError(t, restarted.Start())
		t.Cleanup(func() { _ = restarted.Shutdown(context.Background()) })
		waitUntil(t, 10*time.Second, func() bool { return restarted.IsReady(context.Background()) })

		retryResp, err := restarted.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{a})
		require.NoError(t, err)
		assert.Equal(t, []string{a.JobID}, retryResp.AcceptedJobIDs)

		taskInfo, err := insp.GetTaskInfo(cfg.Queue.Prefix, a.JobID)
		require.NoError(t, err)
		assert.Equal(t, a.JobID, taskInfo.ID)
	})

	t.Run("3. fails startup if consumer is enabled without a pipeline", func(t *testing.T) {
		cfg := newIntegrationConfig(t, rc, nil)
		cfg.Queue.ProcessorEnabled = true

		_, err := NewAsynqQueue(cfg, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no pipeline")
	})

	t.Run("4. processor skips expired jobs, does not retry failures, and idempotently accepts failed job without re-running", func(t *testing.T) {
		cfg, q := newProducerQueue(t, map[string]string{
			"MEDIA_WORKER_MAX_PENDING_JOBS": "5",
		})

		readExpired := newIntegrationJob("", time.Now().Add(-1*time.Second))
		deadlineExpired := newIntegrationJob("", time.Now().Add(2*time.Minute))
		deadlineExpired.JobDeadlineAt = time.Now().Add(-1 * time.Second).UTC().Format(time.RFC3339Nano)
		valid := newIntegrationJob("", time.Now().Add(2*time.Minute))

		var callsMu sync.Mutex
		calls := make([]string, 0)
		proc := &stubProcessor{
			fn: func(_ context.Context, input contract.ThumbnailJobInput) error {
				callsMu.Lock()
				calls = append(calls, input.JobID)
				callsMu.Unlock()
				return errors.New("pipeline failure")
			},
		}

		consumerCfg := cfg
		consumerCfg.Queue.ProcessorEnabled = true
		consumer, err := NewAsynqQueue(consumerCfg, proc)
		require.NoError(t, err)
		require.NoError(t, consumer.Start())
		t.Cleanup(func() { _ = consumer.Shutdown(context.Background()) })

		_, err = q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{readExpired, deadlineExpired, valid})
		require.NoError(t, err)

		waitUntil(t, 10*time.Second, func() bool {
			info, err := insp.GetQueueInfo(cfg.Queue.Prefix)
			return err == nil && info.Archived == 3
		})

		callsMu.Lock()
		assert.Equal(t, []string{valid.JobID}, calls)
		callsMu.Unlock()

		readExpInfo, err := insp.GetTaskInfo(cfg.Queue.Prefix, readExpired.JobID)
		require.NoError(t, err)
		assert.Equal(t, asynq.TaskStateArchived, readExpInfo.State)
		assert.Equal(t, 0, readExpInfo.Retried)
		assert.Contains(t, readExpInfo.LastErr, "READ_TOKEN_EXPIRED")

		deadlineExpInfo, err := insp.GetTaskInfo(cfg.Queue.Prefix, deadlineExpired.JobID)
		require.NoError(t, err)
		assert.Equal(t, asynq.TaskStateArchived, deadlineExpInfo.State)
		assert.Equal(t, 0, deadlineExpInfo.Retried)
		assert.Contains(t, deadlineExpInfo.LastErr, "JOB_DEADLINE_EXPIRED")

		validInfo, err := insp.GetTaskInfo(cfg.Queue.Prefix, valid.JobID)
		require.NoError(t, err)
		assert.Equal(t, asynq.TaskStateArchived, validInfo.State)
		assert.Equal(t, 0, validInfo.Retried)
		assert.Contains(t, validInfo.LastErr, "THUMBNAIL_PIPELINE_FAILED")

		// Idempotent re-enqueue of archived failed job must accept without re-running processor.
		reEnqueueResp, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{valid})
		require.NoError(t, err)
		assert.Equal(t, []string{valid.JobID}, reEnqueueResp.AcceptedJobIDs)

		time.Sleep(250 * time.Millisecond)
		callsMu.Lock()
		assert.Len(t, calls, 1)
		callsMu.Unlock()
	})

	t.Run("5. limits processor concurrency and retains completed jobs", func(t *testing.T) {
		cfg, q := newProducerQueue(t, map[string]string{
			"MEDIA_WORKER_MAX_PENDING_JOBS":  "4",
			"MEDIA_WORKER_QUEUE_CONCURRENCY": "2",
		})

		var running atomic.Int32
		var maximum atomic.Int32
		var relMu sync.Mutex
		releases := make([]chan struct{}, 0, 3)

		proc := &stubProcessor{
			fn: func(ctx context.Context, _ contract.ThumbnailJobInput) error {
				cur := running.Add(1)
				for {
					prev := maximum.Load()
					if cur <= prev || maximum.CompareAndSwap(prev, cur) {
						break
					}
				}
				ch := make(chan struct{})
				relMu.Lock()
				releases = append(releases, ch)
				relMu.Unlock()

				defer running.Add(-1)
				select {
				case <-ch:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}

		releaseAll := func() {
			relMu.Lock()
			for _, ch := range releases {
				select {
				case <-ch:
				default:
					close(ch)
				}
			}
			relMu.Unlock()
		}

		consumerCfg := cfg
		consumerCfg.Queue.ProcessorEnabled = true
		consumer, err := NewAsynqQueue(consumerCfg, proc)
		require.NoError(t, err)
		require.NoError(t, consumer.Start())
		t.Cleanup(func() {
			releaseAll()
			_ = consumer.Shutdown(context.Background())
		})

		batch := []contract.ThumbnailJobInput{
			newIntegrationJob("", time.Now().Add(2*time.Minute)),
			newIntegrationJob("", time.Now().Add(2*time.Minute)),
			newIntegrationJob("", time.Now().Add(2*time.Minute)),
		}
		_, err = q.EnqueueBatch(context.Background(), batch)
		require.NoError(t, err)

		waitUntil(t, 10*time.Second, func() bool {
			relMu.Lock()
			defer relMu.Unlock()
			return len(releases) == 2
		})
		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, int32(2), maximum.Load())

		// Release first job; third should start while maintaining max concurrency 2.
		relMu.Lock()
		close(releases[0])
		relMu.Unlock()

		waitUntil(t, 10*time.Second, func() bool {
			relMu.Lock()
			defer relMu.Unlock()
			return len(releases) == 3
		})
		assert.Equal(t, int32(2), maximum.Load())

		releaseAll()

		waitUntil(t, 10*time.Second, func() bool {
			info, err := insp.GetQueueInfo(cfg.Queue.Prefix)
			return err == nil && info.Completed == 3
		})

		reEnqueue, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{batch[0]})
		require.NoError(t, err)
		assert.Equal(t, []string{batch[0].JobID}, reEnqueue.AcceptedJobIDs)

		taskInfo, err := insp.GetTaskInfo(cfg.Queue.Prefix, batch[0].JobID)
		require.NoError(t, err)
		assert.Equal(t, asynq.TaskStateCompleted, taskInfo.State)
		assert.Equal(t, time.Duration(cfg.Queue.RetentionMs)*time.Millisecond, taskInfo.Retention)
	})

	t.Run("6. rejects new jobs after shutdown", func(t *testing.T) {
		_, q := newProducerQueue(t, nil)
		require.NoError(t, q.Shutdown(context.Background()))

		_, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{
			newIntegrationJob("", time.Now().Add(2*time.Minute)),
		})
		assert.ErrorIs(t, err, ErrQueueUnavailable)
		assert.False(t, q.IsReady(context.Background()))
		assert.True(t, q.IsStopping())
	})

	t.Run("7. preserves a partial batch and accepts retry with the same IDs", func(t *testing.T) {
		cfg, q := newProducerQueue(t, nil)
		a := newIntegrationJob("", time.Now().Add(2*time.Minute))
		b := newIntegrationJob("", time.Now().Add(2*time.Minute))

		originalEnqueue := q.enqueueFn
		var calls int
		q.enqueueFn = func(ctx context.Context, task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
			calls++
			if calls == 2 {
				return nil, errors.New("connection lost")
			}
			return originalEnqueue(ctx, task, opts...)
		}

		_, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{a, b})
		assert.ErrorIs(t, err, ErrQueueUnavailable)

		taskInfo, err := insp.GetTaskInfo(cfg.Queue.Prefix, a.JobID)
		require.NoError(t, err)
		assert.Equal(t, a.JobID, taskInfo.ID)

		// Restore normal enqueue and retry full batch with same IDs.
		q.enqueueFn = originalEnqueue
		retryResp, err := q.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{a, b})
		require.NoError(t, err)
		assert.Equal(t, []string{a.JobID, b.JobID}, retryResp.AcceptedJobIDs)
		assert.Empty(t, retryResp.RejectedJobs)

		qInfo, err := insp.GetQueueInfo(cfg.Queue.Prefix)
		require.NoError(t, err)
		assert.Equal(t, 2, qInfo.Pending)
	})

	t.Run("8. returns unavailable after Redis container stops", func(t *testing.T) {
		ephemeral := startRedisContainer(t)
		t.Cleanup(func() { ephemeral.stop(t) })

		localCfg := newIntegrationConfig(t, ephemeral, map[string]string{
			"MEDIA_WORKER_QUEUE_PREFIX":     "offline-" + uuid.NewString(),
			"MEDIA_WORKER_BATCH_TIMEOUT_MS": "1500",
		})
		localQueue, err := NewAsynqQueue(localCfg, nil)
		require.NoError(t, err)
		require.NoError(t, localQueue.Start())
		t.Cleanup(func() { _ = localQueue.Shutdown(context.Background()) })

		waitUntil(t, 10*time.Second, func() bool { return localQueue.IsReady(context.Background()) })

		ephemeral.stop(t)

		waitUntil(t, 10*time.Second, func() bool { return !localQueue.IsReady(context.Background()) })

		_, err = localQueue.EnqueueBatch(context.Background(), []contract.ThumbnailJobInput{
			newIntegrationJob("", time.Now().Add(2*time.Minute)),
		})
		assert.ErrorIs(t, err, ErrQueueUnavailable)
	})
}
