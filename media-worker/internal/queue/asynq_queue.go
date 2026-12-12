package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/processor"
)

const (
	TaskTypeGenerateThumbnail = "thumbnail:generate"

	reasonReadTokenExpired   = "READ_TOKEN_EXPIRED"
	reasonJobDeadlineExpired = "JOB_DEADLINE_EXPIRED"
	reasonPipelineFailed     = "THUMBNAIL_PIPELINE_FAILED"
	reasonWorkerFailure      = "WORKER_FAILURE"
)

var _ ThumbnailQueue = (*AsynqQueue)(nil)

// AsynqQueue implements ThumbnailQueue on top of Redis using hibiken/asynq and go-redis.
type AsynqQueue struct {
	cfg         config.WorkerConfig
	processor   processor.ThumbnailProcessor
	queueName   string
	redisAddr   string
	redisClient *redis.Client
	client      *asynq.Client
	inspector   *asynq.Inspector

	serverMu sync.Mutex
	server   *asynq.Server

	batchSem        chan struct{}
	inFlightBatches sync.WaitGroup

	activeMu      sync.Mutex
	nextActiveID  uint64
	activeCancels map[uint64]context.CancelFunc

	stopping  atomic.Bool
	closeOnce sync.Once

	pingFn         func(ctx context.Context) (string, error)
	getTaskInfoFn  func(queueName, taskID string) (*asynq.TaskInfo, error)
	getQueueInfoFn func(queueName string) (*asynq.QueueInfo, error)
	enqueueFn      func(ctx context.Context, task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error)
	nowFn          func() time.Time
}

func NewAsynqQueue(cfg config.WorkerConfig, proc processor.ThumbnailProcessor) (*AsynqQueue, error) {
	if cfg.Queue.ProcessorEnabled && proc == nil {
		return nil, errors.New("Thumbnail processor enabled but no pipeline is registered")
	}

	redisAddr := net.JoinHostPort(cfg.Queue.Redis.Host, strconv.Itoa(cfg.Queue.Redis.Port))
	connectTimeout := time.Duration(cfg.Queue.ConnectTimeoutMs) * time.Millisecond
	commandTimeout := time.Duration(cfg.Queue.CommandTimeoutMs) * time.Millisecond

	redisClient := redis.NewClient(&redis.Options{
		Addr:         redisAddr,
		Password:     cfg.Queue.Redis.Password,
		DB:           cfg.Queue.Redis.DB,
		DialTimeout:  connectTimeout,
		ReadTimeout:  commandTimeout,
		WriteTimeout: commandTimeout,
		PoolTimeout:  commandTimeout,
		MaxRetries:   1,
	})

	client := asynq.NewClientFromRedisClient(redisClient)
	inspector := asynq.NewInspectorFromRedisClient(redisClient)

	q := &AsynqQueue{
		cfg:           cfg,
		processor:     proc,
		queueName:     cfg.Queue.Prefix,
		redisAddr:     redisAddr,
		redisClient:   redisClient,
		client:        client,
		inspector:     inspector,
		batchSem:      make(chan struct{}, 1),
		activeCancels: make(map[uint64]context.CancelFunc),
		nowFn:         time.Now,
	}

	q.pingFn = func(ctx context.Context) (string, error) {
		return q.redisClient.Ping(ctx).Result()
	}
	q.getTaskInfoFn = q.inspector.GetTaskInfo
	q.getQueueInfoFn = q.inspector.GetQueueInfo
	q.enqueueFn = q.client.EnqueueContext

	return q, nil
}

func (q *AsynqQueue) Start() error {
	if !q.cfg.Queue.ProcessorEnabled {
		slog.Info("thumbnail consumer disabled")
		return nil
	}
	if q.processor == nil {
		return errors.New("Thumbnail processor enabled but no pipeline is registered")
	}
	if q.IsStopping() {
		return ErrQueueUnavailable
	}

	q.serverMu.Lock()
	defer q.serverMu.Unlock()

	if q.server != nil {
		return nil
	}

	connectTimeout := time.Duration(q.cfg.Queue.ConnectTimeoutMs) * time.Millisecond
	commandTimeout := time.Duration(q.cfg.Queue.CommandTimeoutMs) * time.Millisecond
	shutdownTimeout := time.Duration(q.cfg.Queue.ShutdownTimeoutMs) * time.Millisecond

	srv := asynq.NewServer(
		asynq.RedisClientOpt{
			Addr:         q.redisAddr,
			Password:     q.cfg.Queue.Redis.Password,
			DB:           q.cfg.Queue.Redis.DB,
			DialTimeout:  connectTimeout,
			ReadTimeout:  commandTimeout,
			WriteTimeout: commandTimeout,
		},
		asynq.Config{
			Concurrency:       q.cfg.Queue.Concurrency,
			Queues:            map[string]int{q.queueName: 1},
			ShutdownTimeout:   shutdownTimeout,
			TaskCheckInterval: 100 * time.Millisecond,
			Logger:            asynqSlogLogger{},
			LogLevel:          asynq.WarnLevel,
			ErrorHandler: asynq.ErrorHandlerFunc(func(ctx context.Context, _ *asynq.Task, err error) {
				taskID, _ := asynq.GetTaskID(ctx)
				slog.Warn("thumbnail job failed", "jobId", taskID, "reason", classifyFailureReason(err))
			}),
		},
	)

	mux := asynq.NewServeMux()
	mux.HandleFunc(TaskTypeGenerateThumbnail, q.handleTask)

	if err := srv.Start(mux); err != nil {
		return err
	}

	q.server = srv
	return nil
}

func (q *AsynqQueue) IsStopping() bool {
	return q.stopping.Load()
}

func (q *AsynqQueue) IsReady(ctx context.Context) bool {
	if q.IsStopping() {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}

	pingTimeout := time.Duration(q.cfg.Queue.ConnectTimeoutMs+q.cfg.Queue.CommandTimeoutMs) * time.Millisecond
	if pingTimeout <= 0 {
		pingTimeout = 2 * time.Second
	}
	pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()

	pong, err := q.pingFn(pingCtx)
	return err == nil && pong == "PONG"
}

type batchResult struct {
	resp contract.ThumbnailBatchAcceptedResponse
	err  error
}

func (q *AsynqQueue) EnqueueBatch(
	ctx context.Context,
	jobs []contract.ThumbnailJobInput,
) (contract.ThumbnailBatchAcceptedResponse, error) {
	if q.IsStopping() {
		return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}

	batchTimeout := time.Duration(q.cfg.Queue.BatchTimeoutMs) * time.Millisecond
	batchCtx, cancel := context.WithTimeout(ctx, batchTimeout)
	defer cancel()

	select {
	case q.batchSem <- struct{}{}:
	case <-batchCtx.Done():
		return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
	}

	if q.IsStopping() || batchCtx.Err() != nil {
		<-q.batchSem
		return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
	}

	q.inFlightBatches.Add(1)
	resCh := make(chan batchResult, 1)
	go func() {
		defer func() {
			<-q.batchSem
			q.inFlightBatches.Done()
		}()
		resp, err := q.enqueueBatchLocked(batchCtx, jobs)
		resCh <- batchResult{resp: resp, err: err}
	}()

	select {
	case res := <-resCh:
		if res.err != nil || batchCtx.Err() != nil {
			return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
		}
		return res.resp, nil
	case <-batchCtx.Done():
		return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
	}
}

func (q *AsynqQueue) enqueueBatchLocked(
	ctx context.Context,
	jobs []contract.ThumbnailJobInput,
) (contract.ThumbnailBatchAcceptedResponse, error) {
	resp := contract.NewThumbnailBatchAcceptedResponse()
	seen := make(map[string]struct{}, len(jobs))
	retention := time.Duration(q.cfg.Queue.RetentionMs) * time.Millisecond

	for _, job := range jobs {
		if q.IsStopping() || ctx.Err() != nil {
			return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
		}
		if _, dup := seen[job.JobID]; dup {
			continue
		}
		seen[job.JobID] = struct{}{}

		// 1. Check task existence FIRST so duplicate IDs remain accepted even when full.
		if _, err := q.getTaskInfoFn(q.queueName, job.JobID); err == nil {
			resp.AcceptedJobIDs = append(resp.AcceptedJobIDs, job.JobID)
			continue
		} else if !isTaskOrQueueNotFoundErr(err, q.queueName) {
			return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
		}

		// 2. Check pending capacity (pending + active + scheduled + retry).
		var pendingCount int
		queueInfo, err := q.getQueueInfoFn(q.queueName)
		if err == nil && queueInfo != nil {
			pendingCount = queueInfo.Pending + queueInfo.Active + queueInfo.Scheduled + queueInfo.Retry
		} else if !isQueueNotFoundErr(err, q.queueName) {
			return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
		}

		if pendingCount >= q.cfg.Queue.MaxPendingJobs {
			resp.RejectedJobs = append(resp.RejectedJobs, contract.RejectedThumbnailJob{
				JobID:  job.JobID,
				Reason: contract.RejectionReasonQueueFull,
			})
			continue
		}

		if q.IsStopping() || ctx.Err() != nil {
			return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
		}

		payload, err := json.Marshal(job)
		if err != nil {
			return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
		}

		task := asynq.NewTask(TaskTypeGenerateThumbnail, payload)
		_, err = q.enqueueFn(
			ctx,
			task,
			asynq.Queue(q.queueName),
			asynq.TaskID(job.JobID),
			asynq.MaxRetry(0),
			asynq.Retention(retention),
		)
		if err != nil {
			if errors.Is(err, asynq.ErrTaskIDConflict) {
				resp.AcceptedJobIDs = append(resp.AcceptedJobIDs, job.JobID)
				continue
			}
			return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
		}

		resp.AcceptedJobIDs = append(resp.AcceptedJobIDs, job.JobID)
	}

	if ctx.Err() != nil {
		return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
	}

	return resp, nil
}

func (q *AsynqQueue) handleTask(ctx context.Context, task *asynq.Task) error {
	var job contract.ThumbnailJobInput
	if err := json.Unmarshal(task.Payload(), &job); err != nil {
		return fmt.Errorf("%s: %w", reasonPipelineFailed, asynq.SkipRetry)
	}

	startedAt := time.Now()
	slog.Info("thumbnail job started", "jobId", job.JobID, "sessionId", job.SessionID)

	if q.IsStopping() {
		return fmt.Errorf("%s: %w", reasonPipelineFailed, asynq.SkipRetry)
	}

	now := q.nowFn()
	readExpiresAt, err := time.Parse(time.RFC3339Nano, job.ReadExpiresAt)
	if err != nil || !readExpiresAt.After(now) {
		return fmt.Errorf("%s: %w", reasonReadTokenExpired, asynq.SkipRetry)
	}

	jobDeadlineAt, err := time.Parse(time.RFC3339Nano, job.JobDeadlineAt)
	if err != nil || !jobDeadlineAt.After(now) {
		return fmt.Errorf("%s: %w", reasonJobDeadlineExpired, asynq.SkipRetry)
	}

	jobCtx, cancel := context.WithCancel(ctx)
	activeID, ok := q.registerActiveCancel(cancel)
	if !ok {
		cancel()
		return fmt.Errorf("%s: %w", reasonPipelineFailed, asynq.SkipRetry)
	}
	defer func() {
		q.unregisterActiveCancel(activeID)
		cancel()
		slog.Info(
			"thumbnail job finished",
			"jobId", job.JobID,
			"processingMs", time.Since(startedAt).Milliseconds(),
		)
	}()

	if err := q.processor.Process(jobCtx, job); err != nil {
		return fmt.Errorf("%s: %w", reasonPipelineFailed, asynq.SkipRetry)
	}

	return nil
}

func (q *AsynqQueue) registerActiveCancel(cancel context.CancelFunc) (uint64, bool) {
	q.activeMu.Lock()
	defer q.activeMu.Unlock()
	if q.IsStopping() {
		return 0, false
	}
	q.nextActiveID++
	id := q.nextActiveID
	q.activeCancels[id] = cancel
	return id, true
}

func (q *AsynqQueue) unregisterActiveCancel(id uint64) {
	q.activeMu.Lock()
	delete(q.activeCancels, id)
	q.activeMu.Unlock()
}

func (q *AsynqQueue) cancelActiveJobs() {
	q.activeMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(q.activeCancels))
	for _, cancel := range q.activeCancels {
		cancels = append(cancels, cancel)
	}
	q.activeMu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
}

func (q *AsynqQueue) Shutdown(ctx context.Context) error {
	q.stopping.Store(true)
	q.cancelActiveJobs()

	if ctx == nil {
		ctx = context.Background()
	}
	shutdownTimeout := time.Duration(q.cfg.Queue.ShutdownTimeoutMs) * time.Millisecond
	if shutdownTimeout <= 0 {
		shutdownTimeout = 5 * time.Second
	}
	shutdownCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)

		q.serverMu.Lock()
		srv := q.server
		q.serverMu.Unlock()

		if srv != nil {
			srv.Shutdown()
		}
		q.inFlightBatches.Wait()
	}()

	select {
	case <-done:
	case <-shutdownCtx.Done():
	}

	var closeErr error
	q.closeOnce.Do(func() {
		if q.redisClient != nil {
			closeErr = q.redisClient.Close()
		}
	})

	return closeErr
}

func isQueueNotFoundErr(err error, queueName string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, asynq.ErrQueueNotFound) {
		return true
	}
	return strings.Contains(err.Error(), fmt.Sprintf("queue %q does not exist", queueName))
}

func isTaskOrQueueNotFoundErr(err error, queueName string) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, asynq.ErrTaskNotFound) || isQueueNotFoundErr(err, queueName)
}

func classifyFailureReason(err error) string {
	if err == nil {
		return reasonWorkerFailure
	}
	msg := err.Error()
	for _, known := range []string{
		reasonReadTokenExpired,
		reasonJobDeadlineExpired,
		reasonPipelineFailed,
	} {
		if strings.HasPrefix(msg, known) {
			return known
		}
	}
	return reasonWorkerFailure
}

type asynqSlogLogger struct{}

func (asynqSlogLogger) Debug(...interface{}) {}
func (asynqSlogLogger) Info(...interface{})  {}
func (asynqSlogLogger) Warn(...interface{}) {
	slog.Warn("thumbnail queue consumer warning")
}
func (asynqSlogLogger) Error(...interface{}) {
	slog.Warn("thumbnail queue consumer connection unavailable")
}
func (asynqSlogLogger) Fatal(...interface{}) {
	slog.Error("thumbnail queue consumer fatal error")
}
