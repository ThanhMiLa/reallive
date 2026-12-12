package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"reallive/media-worker/internal/callback"
	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/ffmpeg"
	"reallive/media-worker/internal/httpapi"
	"reallive/media-worker/internal/jobs"
	"reallive/media-worker/internal/processor"
	"reallive/media-worker/internal/queue"
	"reallive/media-worker/internal/storage"
)

type App struct {
	cfg          config.WorkerConfig
	ffmpegRunner *ffmpeg.Runner
	captureSvc   *ffmpeg.DefaultCaptureService
	r2Storage    *storage.R2Storage
	cbClient     *callback.Client
	imageSvc     *processor.ImageService
	pipeline     *processor.PipelineProcessor
	queue        queue.ThumbnailQueue
	jobsSvc      *jobs.Service
	handler      http.Handler

	mu           sync.Mutex
	httpServer   *http.Server
	listenerAddr string
	serveErrCh   chan error
	shutdownOnce sync.Once
}

func New(cfg config.WorkerConfig) (*App, error) {
	return NewWithQueue(cfg, nil)
}

func NewWithQueue(cfg config.WorkerConfig, customQueue queue.ThumbnailQueue) (*App, error) {
	ffmpegRunner := ffmpeg.NewRunner(cfg)
	captureSvc := ffmpeg.NewCaptureService(cfg, ffmpegRunner)
	r2Storage := storage.NewR2Storage(cfg)
	cbClient := callback.NewClient(cfg)
	imageSvc := processor.NewImageService(captureSvc, r2Storage)
	pipeline := processor.NewPipelineProcessor(cfg, imageSvc, cbClient)

	q := customQueue
	if q == nil {
		asynqQueue, err := queue.NewAsynqQueue(cfg, pipeline)
		if err != nil {
			return nil, err
		}
		q = asynqQueue
	}

	jobsSvc := jobs.NewService(cfg, q)
	handler := httpapi.NewHandler(cfg, jobsSvc, q, time.Now())

	return &App{
		cfg:          cfg,
		ffmpegRunner: ffmpegRunner,
		captureSvc:   captureSvc,
		r2Storage:    r2Storage,
		cbClient:     cbClient,
		imageSvc:     imageSvc,
		pipeline:     pipeline,
		queue:        q,
		jobsSvc:      jobsSvc,
		handler:      handler,
	}, nil
}

func (a *App) Handler() http.Handler {
	return a.handler
}

func (a *App) CaptureService() ffmpeg.CaptureService {
	return a.captureSvc
}

func (a *App) ImageService() *processor.ImageService {
	return a.imageSvc
}

func (a *App) Addr() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.listenerAddr
}

func (a *App) ServeErr() <-chan error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.serveErrCh
}

func (a *App) Start(listenAddr string) error {
	if listenAddr == "" {
		listenAddr = fmt.Sprintf("0.0.0.0:%d", a.cfg.HTTP.Port)
	}

	if err := a.queue.Start(); err != nil {
		return err
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		_ = a.queue.Shutdown(context.Background())
		return err
	}

	srv := &http.Server{
		Handler:           a.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errCh := make(chan error, 1)

	a.mu.Lock()
	a.httpServer = srv
	a.listenerAddr = ln.Addr().String()
	a.serveErrCh = errCh
	a.mu.Unlock()

	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	slog.Info("media-worker listening", "addr", a.listenerAddr, "port", a.cfg.HTTP.Port)
	slog.Info(
		"allowed HLS edge source",
		"pattern", fmt.Sprintf("%s/live/{sessionId}/index.m3u8", a.cfg.HTTP.HLSEdgeBaseURL),
	)
	slog.Info(
		"HTTP intake limits configured",
		"maxBatchSize", a.cfg.HTTP.MaxBatchSize,
		"maxBodyBytes", a.cfg.HTTP.MaxBodyBytes,
	)
	return nil
}

func (a *App) Shutdown(ctx context.Context) error {
	var finalErr error
	a.shutdownOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		shutdownTimeout := time.Duration(a.cfg.Queue.ShutdownTimeoutMs) * time.Millisecond
		if shutdownTimeout <= 0 {
			shutdownTimeout = 45 * time.Second
		}
		shutdownCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
		defer cancel()

		var errs []error
		var subMu sync.Mutex
		recordErr := func(err error) {
			if err != nil {
				subMu.Lock()
				errs = append(errs, err)
				subMu.Unlock()
			}
		}

		var wg sync.WaitGroup

		// 1. Begin queue shutdown immediately so /health/ready flips to shutting_down
		// and active consumer jobs receive cancellation signals.
		wg.Add(1)
		go func() {
			defer wg.Done()
			recordErr(a.queue.Shutdown(shutdownCtx))
		}()

		// 2. Drain HTTP server and abort active ffmpeg/storage/callback operations in parallel.
		a.mu.Lock()
		srv := a.httpServer
		a.mu.Unlock()

		if srv != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				recordErr(srv.Shutdown(shutdownCtx))
			}()
		}

		wg.Add(3)
		go func() {
			defer wg.Done()
			recordErr(a.ffmpegRunner.Shutdown(shutdownCtx))
		}()
		go func() {
			defer wg.Done()
			recordErr(a.r2Storage.Shutdown(shutdownCtx))
		}()
		go func() {
			defer wg.Done()
			recordErr(a.cbClient.Shutdown(shutdownCtx))
		}()

		wg.Wait()
		finalErr = errors.Join(errs...)
	})
	return finalErr
}
