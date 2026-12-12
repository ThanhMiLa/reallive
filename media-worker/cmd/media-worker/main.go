package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"reallive/media-worker/internal/app"
	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/ffmpeg"
	"reallive/media-worker/internal/processor"
	"reallive/media-worker/internal/storage"
)

const maxCLIStdinBytes = 262_144

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "healthcheck":
			return runHealthcheck(args[1:])
		case "capture-cli":
			return runCaptureCLI(args[1:])
		case "capture-upload-cli":
			return runCaptureUploadCLI()
		}
	}
	return runServer()
}

func runServer() int {
	cfg, err := config.LoadFromOSEnv()
	if err != nil {
		var cfgErr *config.ConfigurationError
		if errors.As(err, &cfgErr) {
			slog.Error(cfgErr.Error())
		} else {
			slog.Error("media-worker failed to start")
		}
		return 1
	}

	application, err := app.New(cfg)
	if err != nil {
		slog.Error("media-worker failed to start")
		return 1
	}

	if err := application.Start(""); err != nil {
		slog.Error("media-worker failed to start")
		return 1
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	exitCode := 0
	select {
	case <-sigCh:
	case serveErr := <-application.ServeErr():
		if serveErr != nil {
			slog.Error("HTTP server stopped unexpectedly")
			exitCode = 1
		}
	}

	if err := application.Shutdown(context.Background()); err != nil {
		slog.Warn("graceful shutdown completed with warnings")
	}
	return exitCode
}

func runHealthcheck(args []string) int {
	ready := slices.Contains(args, "--ready")
	port := 8090
	if rawPort := strings.TrimSpace(os.Getenv("PORT")); rawPort != "" {
		parsed, err := strconv.Atoi(rawPort)
		if err != nil || parsed < 1 || parsed > 65535 {
			return 1
		}
		port = parsed
	}

	path := "/health/live"
	if ready {
		path = "/health/ready"
	}
	target := fmt.Sprintf("http://127.0.0.1:%d%s", port, path)

	client := &http.Client{Timeout: 2500 * time.Millisecond}
	resp, err := client.Get(target)
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return 0
	}
	return 1
}

func readCLIJobFromStdin() (contract.ThumbnailJobInput, error) {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, maxCLIStdinBytes+1))
	if err != nil {
		return contract.ThumbnailJobInput{}, errors.New("INVALID_INPUT")
	}
	if len(raw) > maxCLIStdinBytes {
		return contract.ThumbnailJobInput{}, errors.New("INPUT_TOO_LARGE")
	}
	var job contract.ThumbnailJobInput
	if err := json.Unmarshal(raw, &job); err != nil {
		return contract.ThumbnailJobInput{}, errors.New("INVALID_INPUT")
	}
	return job, nil
}

func setupCLISignalContext() (context.Context, context.CancelFunc, *atomic.Int32) {
	ctx, cancel := context.WithCancel(context.Background())
	var sigCode atomic.Int32
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		select {
		case sig := <-sigCh:
			if sig == syscall.SIGTERM {
				sigCode.CompareAndSwap(0, 143)
			} else {
				sigCode.CompareAndSwap(0, 130)
			}
			cancel()
		case <-ctx.Done():
		}
		signal.Stop(sigCh)
	}()

	return ctx, cancel, &sigCode
}

type captureCLIOutput struct {
	ffmpeg.CapturedThumbnail
	Kept bool `json:"kept"`
}

func runCaptureCLI(args []string) int {
	allowedCodes := map[string]struct{}{
		"INPUT_TOO_LARGE":      {},
		"INVALID_INPUT":        {},
		"INVALID_JOB":          {},
		"JOB_EXPIRED":          {},
		"INVALID_READ_TOKEN":   {},
		"INVALID_JPEG":         {},
		"CAPTURE_TIMEOUT":      {},
		"CAPTURE_ABORTED":      {},
		"PROCESS_START_FAILED": {},
		"PROCESS_OUTPUT_LIMIT": {},
		"PROCESS_FAILED":       {},
	}

	ctx, cancel, sigCode := setupCLISignalContext()
	defer cancel()

	fail := func(err error) int {
		code := "CAPTURE_FAILED"
		if err != nil {
			if _, ok := allowedCodes[err.Error()]; ok {
				code = err.Error()
			}
		}
		_, _ = fmt.Fprintln(os.Stderr, code)
		if sc := int(sigCode.Load()); sc != 0 {
			return sc
		}
		return 1
	}

	job, err := readCLIJobFromStdin()
	if err != nil {
		return fail(err)
	}
	cfg, err := config.LoadFromOSEnv()
	if err != nil {
		return fail(err)
	}

	runner := ffmpeg.NewRunner(cfg)
	defer func() { _ = runner.Shutdown(context.Background()) }()
	captureSvc := ffmpeg.NewCaptureService(cfg, runner)

	res, err := captureSvc.Capture(ctx, job)
	if err != nil {
		return fail(err)
	}

	keep := slices.Contains(args, "--keep-output")
	if !keep || ctx.Err() != nil {
		if relErr := captureSvc.Release(res); relErr != nil {
			return fail(relErr)
		}
	}
	if ctx.Err() != nil {
		return fail(errors.New("CAPTURE_ABORTED"))
	}

	encoded, err := json.Marshal(captureCLIOutput{CapturedThumbnail: res, Kept: keep})
	if err != nil {
		return fail(err)
	}
	_, _ = fmt.Fprintln(os.Stdout, string(encoded))
	return 0
}

func runCaptureUploadCLI() int {
	allowedCodes := map[string]struct{}{
		"INPUT_TOO_LARGE":         {},
		"INVALID_INPUT":           {},
		"INVALID_JOB":             {},
		"JOB_EXPIRED":             {},
		"INVALID_READ_TOKEN":      {},
		"INVALID_JPEG":            {},
		"CAPTURE_TIMEOUT":         {},
		"CAPTURE_ABORTED":         {},
		"PROCESS_START_FAILED":    {},
		"PROCESS_OUTPUT_LIMIT":    {},
		"PROCESS_FAILED":          {},
		"R2_NOT_CONFIGURED":       {},
		"INVALID_UPLOAD_INPUT":    {},
		"UPLOAD_FILE_READ_FAILED": {},
		"UPLOAD_TIMEOUT":          {},
		"UPLOAD_ABORTED":          {},
		"R2_UPLOAD_FAILED":        {},
	}

	ctx, cancel, sigCode := setupCLISignalContext()
	defer cancel()

	fail := func(err error) int {
		code := "CAPTURE_FAILED"
		if err != nil {
			if _, ok := allowedCodes[err.Error()]; ok {
				code = err.Error()
			}
		}
		_, _ = fmt.Fprintln(os.Stderr, code)
		if sc := int(sigCode.Load()); sc != 0 {
			return sc
		}
		return 1
	}

	job, err := readCLIJobFromStdin()
	if err != nil {
		return fail(err)
	}
	cfg, err := config.LoadFromOSEnv()
	if err != nil {
		return fail(err)
	}

	runner := ffmpeg.NewRunner(cfg)
	defer func() { _ = runner.Shutdown(context.Background()) }()
	r2 := storage.NewR2Storage(cfg)
	defer func() { _ = r2.Shutdown(context.Background()) }()

	captureSvc := ffmpeg.NewCaptureService(cfg, runner)
	imageSvc := processor.NewImageService(captureSvc, r2)

	stored, err := imageSvc.Create(ctx, job)
	if err != nil {
		return fail(err)
	}
	if ctx.Err() != nil {
		return fail(errors.New("UPLOAD_ABORTED"))
	}

	encoded, err := json.Marshal(stored)
	if err != nil {
		return fail(err)
	}
	_, _ = fmt.Fprintln(os.Stdout, string(encoded))
	return 0
}
