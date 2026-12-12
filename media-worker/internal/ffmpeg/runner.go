package ffmpeg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

var (
	ErrCaptureAborted       = errors.New("CAPTURE_ABORTED")
	ErrInvalidReadToken     = errors.New("INVALID_READ_TOKEN")
	ErrInvalidJob           = errors.New("INVALID_JOB")
	ErrCaptureTimeout       = errors.New("CAPTURE_TIMEOUT")
	ErrProcessStartFailed   = errors.New("PROCESS_START_FAILED")
	ErrProcessOutputLimit   = errors.New("PROCESS_OUTPUT_LIMIT")
	ErrProcessFailed        = errors.New("PROCESS_FAILED")
	ErrInvalidJPEG          = errors.New("INVALID_JPEG")
	ErrJobExpired           = errors.New("JOB_EXPIRED")
	ErrInvalidTempDirectory = errors.New("INVALID_TEMP_DIRECTORY")
)

var jpegMagicBytes = [3]byte{0xff, 0xd8, 0xff}

var _ FfmpegRunner = (*Runner)(nil)

type activeRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type Runner struct {
	cfg      config.WorkerConfig
	mu       sync.Mutex
	stopping bool
	nextID   uint64
	active   map[uint64]activeRun
}

func NewRunner(cfg config.WorkerConfig) *Runner {
	return &Runner{
		cfg:    cfg,
		active: make(map[uint64]activeRun),
	}
}

func (r *Runner) ExtractThumbnail(ctx context.Context, req ExtractThumbnailRequest) (ExtractedThumbnail, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	stopping := r.stopping
	r.mu.Unlock()
	if stopping || ctx.Err() != nil {
		return ExtractedThumbnail{}, ErrCaptureAborted
	}
	if req.ReadToken == "" || strings.ContainsAny(req.ReadToken, "\r\n") {
		return ExtractedThumbnail{}, ErrInvalidReadToken
	}
	if strings.ContainsAny(req.PlaybackURL, "\r\n") {
		return ExtractedThumbnail{}, ErrInvalidJob
	}
	if req.Timeout <= 0 {
		return ExtractedThumbnail{}, ErrCaptureTimeout
	}

	abortCtx, abortCancel := context.WithCancel(ctx)
	done := make(chan struct{})

	r.mu.Lock()
	if r.stopping {
		r.mu.Unlock()
		abortCancel()
		return ExtractedThumbnail{}, ErrCaptureAborted
	}
	r.nextID++
	id := r.nextID
	r.active[id] = activeRun{cancel: abortCancel, done: done}
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.active, id)
		r.mu.Unlock()
		abortCancel()
		close(done)
	}()

	deadline := time.Now().Add(req.Timeout)
	remaining := func() time.Duration {
		return time.Until(deadline)
	}

	threads := strconv.Itoa(r.cfg.Job.FFmpegThreads)
	filter := fmt.Sprintf(
		"scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:black,setsar=1",
		req.Width,
		req.Height,
		req.Width,
		req.Height,
	)

	ffconcat := fmt.Sprintf(
		"ffconcat version 1.0\nfile '%s'\noption headers 'Authorization: Bearer %s'\noption live_start_index -1\n",
		escapeFFConcatSingleQuoted(req.PlaybackURL),
		escapeFFConcatSingleQuoted(req.ReadToken),
	)

	extractArgs := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-nostdin",
		"-threads", threads,
		"-filter_threads", threads,
		"-protocol_whitelist", "pipe,http,https,tcp,tls,crypto",
		"-f", "concat",
		"-safe", "0",
		"-i", "pipe:3",
		"-map", "0:v:0",
		"-an",
		"-sn",
		"-dn",
		"-vf", filter,
		"-frames:v", "1",
		"-threads", threads,
		"-fs", strconv.FormatInt(r.cfg.Job.MaxJPEGBytes, 10),
		"-y", req.OutputPath,
	}

	if _, err := r.run(abortCtx, r.cfg.Job.FFmpegPath, extractArgs, remaining(), ffconcat); err != nil {
		return ExtractedThumbnail{}, err
	}

	sizeBytes, err := r.validateOutputFile(req.OutputPath)
	if err != nil {
		return ExtractedThumbnail{}, err
	}

	probeArgs := []string{
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name,width,height",
		"-of", "json",
		req.OutputPath,
	}
	probeOutput, err := r.run(abortCtx, r.cfg.Job.FFprobePath, probeArgs, remaining(), "")
	if err != nil {
		return ExtractedThumbnail{}, err
	}

	stream, err := parseAndValidateProbeOutput(probeOutput, req.Width, req.Height)
	if err != nil {
		return ExtractedThumbnail{}, err
	}

	verifyArgs := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-nostdin",
		"-threads", threads,
		"-i", req.OutputPath,
		"-frames:v", "1",
		"-f", "null",
		"-",
	}
	if _, err := r.run(abortCtx, r.cfg.Job.FFmpegPath, verifyArgs, remaining(), ""); err != nil {
		return ExtractedThumbnail{}, err
	}

	return ExtractedThumbnail{
		FilePath:    req.OutputPath,
		Width:       stream.Width,
		Height:      stream.Height,
		SizeBytes:   sizeBytes,
		ContentType: contract.ContentTypeJPEG,
	}, nil
}

func (r *Runner) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	r.stopping = true
	runs := make([]activeRun, 0, len(r.active))
	for _, run := range r.active {
		runs = append(runs, run)
	}
	r.mu.Unlock()

	for _, run := range runs {
		run.cancel()
	}

	for _, run := range runs {
		select {
		case <-run.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r *Runner) validateOutputFile(outputPath string) (int64, error) {
	info, err := os.Lstat(outputPath)
	if err != nil {
		return 0, ErrInvalidJPEG
	}
	if info.Mode()&os.ModeSymlink != 0 ||
		!info.Mode().IsRegular() ||
		info.Size() <= 0 ||
		info.Size() > r.cfg.Job.MaxJPEGBytes {
		return 0, ErrInvalidJPEG
	}

	fd, err := syscall.Open(outputPath, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, ErrInvalidJPEG
	}
	file := os.NewFile(uintptr(fd), outputPath)
	defer file.Close()

	var magic [3]byte
	if _, err := io.ReadFull(file, magic[:]); err != nil || magic != jpegMagicBytes {
		return 0, ErrInvalidJPEG
	}
	return info.Size(), nil
}

type ffprobeStream struct {
	CodecName string `json:"codec_name"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

type ffprobeResult struct {
	Streams []ffprobeStream `json:"streams"`
}

func parseAndValidateProbeOutput(output string, expectedWidth int, expectedHeight int) (ffprobeStream, error) {
	var parsed ffprobeResult
	if err := json.Unmarshal([]byte(output), &parsed); err != nil {
		return ffprobeStream{}, ErrInvalidJPEG
	}
	if len(parsed.Streams) == 0 {
		return ffprobeStream{}, ErrInvalidJPEG
	}
	stream := parsed.Streams[0]
	if stream.CodecName != "mjpeg" || stream.Width != expectedWidth || stream.Height != expectedHeight {
		return ffprobeStream{}, ErrInvalidJPEG
	}
	return stream, nil
}

type limitedOutputTracker struct {
	mu       sync.Mutex
	limit    int64
	total    int64
	exceeded bool
	stdout   bytes.Buffer
	onLimit  func()
}

type trackedWriter struct {
	tracker       *limitedOutputTracker
	captureStdout bool
}

func (w *trackedWriter) Write(p []byte) (int, error) {
	w.tracker.mu.Lock()
	if w.tracker.exceeded {
		w.tracker.mu.Unlock()
		return len(p), nil
	}
	w.tracker.total += int64(len(p))
	if w.tracker.total > w.tracker.limit {
		w.tracker.exceeded = true
		onLimit := w.tracker.onLimit
		w.tracker.mu.Unlock()
		if onLimit != nil {
			onLimit()
		}
		return len(p), nil
	}
	if w.captureStdout {
		_, _ = w.tracker.stdout.Write(p)
	}
	w.tracker.mu.Unlock()
	return len(p), nil
}

func (r *Runner) run(
	abortCtx context.Context,
	program string,
	args []string,
	timeout time.Duration,
	privateInput string,
) (string, error) {
	if timeout <= 0 {
		return "", ErrCaptureTimeout
	}
	if abortCtx.Err() != nil {
		return "", ErrCaptureAborted
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()

	var reasonMu sync.Mutex
	var failureReason error
	terminate := func(reason error) {
		reasonMu.Lock()
		if failureReason == nil {
			failureReason = reason
		}
		reasonMu.Unlock()
		runCancel()
	}

	cmd := exec.CommandContext(runCtx, program, args...)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = time.Duration(r.cfg.Job.TerminationGraceMs) * time.Millisecond

	tracker := &limitedOutputTracker{
		limit: r.cfg.Job.ProcessOutputBytes,
		onLimit: func() {
			terminate(ErrProcessOutputLimit)
		},
	}
	cmd.Stdout = &trackedWriter{tracker: tracker, captureStdout: true}
	cmd.Stderr = &trackedWriter{tracker: tracker, captureStdout: false}

	var pipeReader *os.File
	var pipeWriter *os.File
	if privateInput != "" {
		var err error
		pipeReader, pipeWriter, err = os.Pipe()
		if err != nil {
			return "", ErrProcessStartFailed
		}
		cmd.ExtraFiles = []*os.File{pipeReader}
	}

	stopAbortWatch := context.AfterFunc(abortCtx, func() {
		terminate(ErrCaptureAborted)
	})
	defer stopAbortWatch()

	timer := time.AfterFunc(timeout, func() {
		terminate(ErrCaptureTimeout)
	})
	defer timer.Stop()

	if err := cmd.Start(); err != nil {
		if pipeReader != nil {
			_ = pipeReader.Close()
		}
		if pipeWriter != nil {
			_ = pipeWriter.Close()
		}
		timer.Stop()
		stopAbortWatch()
		reasonMu.Lock()
		reason := failureReason
		reasonMu.Unlock()
		if reason != nil {
			return "", reason
		}
		return "", ErrProcessStartFailed
	}

	if pipeReader != nil {
		_ = pipeReader.Close()
	}

	var writerWG sync.WaitGroup
	if pipeWriter != nil {
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			defer pipeWriter.Close()
			_, _ = io.WriteString(pipeWriter, privateInput)
		}()
	}

	waitErr := cmd.Wait()
	writerWG.Wait()
	timer.Stop()
	stopAbortWatch()

	reasonMu.Lock()
	reason := failureReason
	reasonMu.Unlock()
	if reason != nil {
		return "", reason
	}
	if waitErr != nil {
		return "", ErrProcessFailed
	}

	tracker.mu.Lock()
	out := tracker.stdout.String()
	tracker.mu.Unlock()
	return out, nil
}

func escapeFFConcatSingleQuoted(value string) string {
	return strings.ReplaceAll(value, "'", `'\''`)
}
