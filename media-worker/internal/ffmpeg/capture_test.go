package ffmpeg

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

type hlsFixture struct {
	dir                string
	server             *httptest.Server
	baseURL            string
	token              string
	portraitSessionID  string
	mu                 sync.Mutex
	paths              []string
	disconnectSegments atomic.Bool
}

func setupHLSFixture(t *testing.T) *hlsFixture {
	t.Helper()

	dir := t.TempDir()
	generateHLSStream(t, "testsrc=size=320x240:rate=10", filepath.Join(dir, "index.m3u8"))
	generateHLSStream(t, "testsrc=size=240x480:rate=10", filepath.Join(dir, "portrait.m3u8"))

	fixture := &hlsFixture{
		dir:               dir,
		token:             "integration-secret-token-xyz",
		portraitSessionID: uuid.NewString(),
	}

	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		fixture.paths = append(fixture.paths, r.URL.Path)
		fixture.mu.Unlock()

		if r.Header.Get("Authorization") != "Bearer "+fixture.token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		if fixture.disconnectSegments.Load() && strings.HasSuffix(r.URL.Path, ".ts") {
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		fileName := filepath.Base(r.URL.Path)
		if strings.Contains(r.URL.Path, fixture.portraitSessionID) && strings.HasSuffix(r.URL.Path, "index.m3u8") {
			fileName = "portrait.m3u8"
		}
		data, err := os.ReadFile(filepath.Join(dir, fileName))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	t.Cleanup(fixture.server.Close)
	fixture.baseURL = fixture.server.URL
	return fixture
}

func generateHLSStream(t *testing.T, source string, outputPath string) {
	t.Helper()
	cmd := exec.Command(
		"ffmpeg",
		"-hide_banner",
		"-loglevel", "error",
		"-f", "lavfi",
		"-i", source,
		"-t", "2",
		"-c:v", "mpeg2video",
		"-f", "hls",
		"-hls_time", "1",
		"-hls_list_size", "0",
		outputPath,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "fixture generation failed: %s", string(out))
}

func loadTestConfig(t *testing.T, overrides map[string]string) config.WorkerConfig {
	t.Helper()
	cfg, err := config.LoadWorkerConfig(overrides)
	require.NoError(t, err)
	return cfg
}

func hasJobDir(t *testing.T, root string, jobID string) bool {
	t.Helper()
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	prefix := "thumbnail-" + jobID + "-"
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			return true
		}
	}
	return false
}

func TestCapture_ValidLandscapeAndRelease(t *testing.T) {
	fixture := setupHLSFixture(t)
	tempDir := t.TempDir()
	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": fixture.baseURL,
		"MEDIA_WORKER_TEMP_DIR":          tempDir,
	})

	runner := NewRunner(cfg)
	t.Cleanup(func() { _ = runner.Shutdown(context.Background()) })
	service := NewCaptureService(cfg, runner)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	future := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)

	image, err := service.Capture(context.Background(), contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   fixture.baseURL + "/live/" + sessionID + "/index.m3u8",
		ReadToken:     fixture.token,
		ReadExpiresAt: future,
		JobDeadlineAt: future,
	})
	require.NoError(t, err)
	assert.Equal(t, 640, image.Width)
	assert.Equal(t, 360, image.Height)
	assert.Equal(t, contract.ContentTypeJPEG, image.ContentType)
	assert.Greater(t, image.SizeBytes, int64(0))

	raw, err := os.ReadFile(image.FilePath)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(raw), 3)
	assert.Equal(t, []byte{0xff, 0xd8, 0xff}, raw[:3])

	fixture.mu.Lock()
	sawTS := false
	for _, p := range fixture.paths {
		if strings.HasSuffix(p, ".ts") {
			sawTS = true
			break
		}
	}
	fixture.mu.Unlock()
	assert.True(t, sawTS, "expected ffmpeg to request at least one .ts segment")

	require.NoError(t, service.Release(image))
	assert.False(t, hasJobDir(t, tempDir, jobID))
}

func TestCapture_PortraitAndLandscapeConcurrent(t *testing.T) {
	fixture := setupHLSFixture(t)
	tempDir := t.TempDir()
	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": fixture.baseURL,
		"MEDIA_WORKER_TEMP_DIR":          tempDir,
	})

	runner := NewRunner(cfg)
	t.Cleanup(func() { _ = runner.Shutdown(context.Background()) })
	service := NewCaptureService(cfg, runner)

	future := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
	sessions := []string{fixture.portraitSessionID, uuid.NewString()}
	images := make([]CapturedThumbnail, len(sessions))
	errs := make([]error, len(sessions))

	var wg sync.WaitGroup
	for i, sessionID := range sessions {
		wg.Add(1)
		go func(idx int, sid string) {
			defer wg.Done()
			images[idx], errs[idx] = service.Capture(context.Background(), contract.ThumbnailJobInput{
				JobID:         uuid.NewString(),
				SessionID:     sid,
				PlaybackURL:   fixture.baseURL + "/live/" + sid + "/index.m3u8",
				ReadToken:     fixture.token,
				ReadExpiresAt: future,
				JobDeadlineAt: future,
			})
		}(i, sessionID)
	}
	wg.Wait()

	for i := range images {
		require.NoError(t, errs[i])
		defer func(img CapturedThumbnail) {
			assert.NoError(t, service.Release(img))
		}(images[i])
		assert.Equal(t, 640, images[i].Width)
		assert.Equal(t, 360, images[i].Height)
		assert.Equal(t, contract.ContentTypeJPEG, images[i].ContentType)
		assert.Greater(t, images[i].SizeBytes, int64(0))
	}
	assert.NotEqual(t, images[0].Directory, images[1].Directory)
}

func TestCapture_WrongBearerTokenDoesNotLeakToken(t *testing.T) {
	fixture := setupHLSFixture(t)
	tempDir := t.TempDir()
	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": fixture.baseURL,
		"MEDIA_WORKER_TEMP_DIR":          tempDir,
	})

	runner := NewRunner(cfg)
	t.Cleanup(func() { _ = runner.Shutdown(context.Background()) })
	service := NewCaptureService(cfg, runner)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	badToken := "super-secret-wrong-bearer-token-999"
	future := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)

	_, err := service.Capture(context.Background(), contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   fixture.baseURL + "/live/" + sessionID + "/index.m3u8",
		ReadToken:     badToken,
		ReadExpiresAt: future,
		JobDeadlineAt: future,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrProcessFailed)
	assert.NotContains(t, err.Error(), badToken)
	assert.NotContains(t, err.Error(), "Authorization")
	assert.False(t, hasJobDir(t, tempDir, jobID))
}

func TestCapture_StalledSourceTimeoutAndCleanup(t *testing.T) {
	unblock := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer func() {
		close(unblock)
		stalled.Close()
	}()

	tempDir := t.TempDir()
	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": stalled.URL,
		"MEDIA_WORKER_TEMP_DIR":          tempDir,
	})
	cfg.Timeouts.FFmpegMs = 300

	runner := NewRunner(cfg)
	t.Cleanup(func() { _ = runner.Shutdown(context.Background()) })
	service := NewCaptureService(cfg, runner)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	future := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)

	_, err := service.Capture(context.Background(), contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   stalled.URL + "/live/" + sessionID + "/index.m3u8",
		ReadToken:     "stalled-secret-token",
		ReadExpiresAt: future,
		JobDeadlineAt: future,
	})
	require.ErrorIs(t, err, ErrCaptureTimeout)
	assert.False(t, hasJobDir(t, tempDir, jobID))
}

func TestCapture_ShutdownAbortsRunningProcessAndHidesTokenFromArgv(t *testing.T) {
	seenRequest := make(chan struct{}, 1)
	unblock := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case seenRequest <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer func() {
		close(unblock)
		stalled.Close()
	}()

	tempDir := t.TempDir()
	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": stalled.URL,
		"MEDIA_WORKER_TEMP_DIR":          tempDir,
		"MEDIA_WORKER_FFMPEG_TIMEOUT_MS": "15000",
	})

	runner := NewRunner(cfg)
	service := NewCaptureService(cfg, runner)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	secretToken := "very-sensitive-jwt-token-must-not-appear-in-argv"
	future := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)

	captureErrCh := make(chan error, 1)
	go func() {
		_, err := service.Capture(context.Background(), contract.ThumbnailJobInput{
			JobID:         jobID,
			SessionID:     sessionID,
			PlaybackURL:   stalled.URL + "/live/" + sessionID + "/index.m3u8",
			ReadToken:     secretToken,
			ReadExpiresAt: future,
			JobDeadlineAt: future,
		})
		captureErrCh <- err
	}()

	select {
	case <-seenRequest:
	case <-time.After(10 * time.Second):
		t.Fatal("ffmpeg did not request stalled HLS endpoint")
	}

	psOut, err := exec.Command("ps", "-axo", "pid=,ppid=,args=").Output()
	require.NoError(t, err)
	assert.NotContains(t, string(psOut), secretToken)
	assert.NotContains(t, string(psOut), "Authorization: Bearer")

	require.NoError(t, runner.Shutdown(context.Background()))

	select {
	case err := <-captureErrCh:
		require.ErrorIs(t, err, ErrCaptureAborted)
	case <-time.After(5 * time.Second):
		t.Fatal("capture did not exit after Shutdown")
	}
	assert.False(t, hasJobDir(t, tempDir, jobID))
}

func TestCapture_RejectsExpiredAndInvalidJobs(t *testing.T) {
	tempDir := t.TempDir()
	baseURL := "http://127.0.0.1:8888"
	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": baseURL,
		"MEDIA_WORKER_TEMP_DIR":          tempDir,
	})
	runner := NewRunner(cfg)
	t.Cleanup(func() { _ = runner.Shutdown(context.Background()) })
	service := NewCaptureService(cfg, runner)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	future := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
	past := time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)

	validJob := contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   baseURL + "/live/" + sessionID + "/index.m3u8",
		ReadToken:     "test-token",
		ReadExpiresAt: future,
		JobDeadlineAt: future,
	}

	expiredToken := validJob
	expiredToken.ReadExpiresAt = past
	_, err := service.Capture(context.Background(), expiredToken)
	require.ErrorIs(t, err, ErrJobExpired)

	expiredDeadline := validJob
	expiredDeadline.JobDeadlineAt = past
	_, err = service.Capture(context.Background(), expiredDeadline)
	require.ErrorIs(t, err, ErrJobExpired)

	badTimestamp := validJob
	badTimestamp.ReadExpiresAt = "2030-01-15"
	_, err = service.Capture(context.Background(), badTimestamp)
	require.ErrorIs(t, err, ErrJobExpired)

	invalidURLs := []string{
		"http://invalid.example/live/" + sessionID + "/index.m3u8",
		"http://127.0.0.1:9999/live/" + sessionID + "/index.m3u8",
		"https://127.0.0.1:8888/live/" + sessionID + "/index.m3u8",
		"http://user:pass@127.0.0.1:8888/live/" + sessionID + "/index.m3u8",
		baseURL + "/live/" + sessionID + "/index.m3u8?token=1",
		baseURL + "/live/" + sessionID + "/index.m3u8#frag",
		baseURL + "/live/" + uuid.NewString() + "/index.m3u8",
		baseURL + "/other/" + sessionID + "/index.m3u8",
	}
	for _, u := range invalidURLs {
		invalid := validJob
		invalid.PlaybackURL = u
		_, err := service.Capture(context.Background(), invalid)
		require.ErrorIs(t, err, ErrInvalidJob, "expected INVALID_JOB for %s", u)
	}

	badJobID := validJob
	badJobID.JobID = "not-a-uuid"
	_, err = service.Capture(context.Background(), badJobID)
	require.ErrorIs(t, err, ErrInvalidJob)

	badSessionID := validJob
	badSessionID.SessionID = "not-a-uuid"
	_, err = service.Capture(context.Background(), badSessionID)
	require.ErrorIs(t, err, ErrInvalidJob)
}

func TestCapture_RejectsCorruptJPEGAndCleansDirectory(t *testing.T) {
	tempDir := t.TempDir()
	fakeFFmpeg := filepath.Join(tempDir, "fake-ffmpeg.sh")
	script := "#!/bin/sh\nfor last; do :; done\nprintf 'not a JPEG' > \"$last\"\n"
	require.NoError(t, os.WriteFile(fakeFFmpeg, []byte(script), 0o700))

	baseURL := "http://127.0.0.1:8888"
	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": baseURL,
		"MEDIA_WORKER_TEMP_DIR":          tempDir,
		"MEDIA_WORKER_FFMPEG_PATH":       fakeFFmpeg,
	})
	runner := NewRunner(cfg)
	t.Cleanup(func() { _ = runner.Shutdown(context.Background()) })
	service := NewCaptureService(cfg, runner)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	future := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)

	_, err := service.Capture(context.Background(), contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   baseURL + "/live/" + sessionID + "/index.m3u8",
		ReadToken:     "test-token",
		ReadExpiresAt: future,
		JobDeadlineAt: future,
	})
	require.ErrorIs(t, err, ErrInvalidJPEG)
	assert.False(t, hasJobDir(t, tempDir, jobID))
}

func TestCapture_SegmentDisconnectCleansDirectory(t *testing.T) {
	fixture := setupHLSFixture(t)
	fixture.disconnectSegments.Store(true)
	defer fixture.disconnectSegments.Store(false)

	tempDir := t.TempDir()
	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": fixture.baseURL,
		"MEDIA_WORKER_TEMP_DIR":          tempDir,
	})
	runner := NewRunner(cfg)
	t.Cleanup(func() { _ = runner.Shutdown(context.Background()) })
	service := NewCaptureService(cfg, runner)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	future := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)

	_, err := service.Capture(context.Background(), contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   fixture.baseURL + "/live/" + sessionID + "/index.m3u8",
		ReadToken:     fixture.token,
		ReadExpiresAt: future,
		JobDeadlineAt: future,
	})
	require.ErrorIs(t, err, ErrProcessFailed)
	assert.False(t, hasJobDir(t, tempDir, jobID))
}

func TestRunner_OutputLimitAndValidation(t *testing.T) {
	tempDir := t.TempDir()
	noisyScript := filepath.Join(tempDir, "noisy-ffmpeg.sh")
	script := "#!/bin/sh\ndd if=/dev/zero bs=1024 count=8 2>/dev/null | tr '\\0' 'x' >&2\nsleep 5\n"
	require.NoError(t, os.WriteFile(noisyScript, []byte(script), 0o700))

	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_TEMP_DIR":             tempDir,
		"MEDIA_WORKER_FFMPEG_PATH":          noisyScript,
		"MEDIA_WORKER_PROCESS_OUTPUT_BYTES": "1024",
	})
	runner := NewRunner(cfg)
	t.Cleanup(func() { _ = runner.Shutdown(context.Background()) })

	_, err := runner.ExtractThumbnail(context.Background(), ExtractThumbnailRequest{
		PlaybackURL: "http://127.0.0.1:8888/live/test/index.m3u8",
		ReadToken:   "token",
		OutputPath:  filepath.Join(tempDir, "out.jpg"),
		Width:       640,
		Height:      360,
		Timeout:     5 * time.Second,
	})
	require.ErrorIs(t, err, ErrProcessOutputLimit)

	_, err = runner.ExtractThumbnail(context.Background(), ExtractThumbnailRequest{
		PlaybackURL: "http://127.0.0.1:8888/live/test/index.m3u8",
		ReadToken:   "",
		OutputPath:  filepath.Join(tempDir, "out.jpg"),
		Width:       640,
		Height:      360,
		Timeout:     time.Second,
	})
	require.ErrorIs(t, err, ErrInvalidReadToken)

	_, err = runner.ExtractThumbnail(context.Background(), ExtractThumbnailRequest{
		PlaybackURL: "http://127.0.0.1:8888/live/test/index.m3u8",
		ReadToken:   "bad\ntoken",
		OutputPath:  filepath.Join(tempDir, "out.jpg"),
		Width:       640,
		Height:      360,
		Timeout:     time.Second,
	})
	require.ErrorIs(t, err, ErrInvalidReadToken)

	_, err = runner.ExtractThumbnail(context.Background(), ExtractThumbnailRequest{
		PlaybackURL: "http://127.0.0.1:8888/live/test/index.m3u8\r\n",
		ReadToken:   "token",
		OutputPath:  filepath.Join(tempDir, "out.jpg"),
		Width:       640,
		Height:      360,
		Timeout:     time.Second,
	})
	require.ErrorIs(t, err, ErrInvalidJob)

	_, err = runner.ExtractThumbnail(context.Background(), ExtractThumbnailRequest{
		PlaybackURL: "http://127.0.0.1:8888/live/test/index.m3u8",
		ReadToken:   "token",
		OutputPath:  filepath.Join(tempDir, "out.jpg"),
		Width:       640,
		Height:      360,
		Timeout:     0,
	})
	require.ErrorIs(t, err, ErrCaptureTimeout)

	missingCfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_TEMP_DIR":    tempDir,
		"MEDIA_WORKER_FFMPEG_PATH": filepath.Join(tempDir, "does-not-exist"),
	})
	missingRunner := NewRunner(missingCfg)
	_, err = missingRunner.ExtractThumbnail(context.Background(), ExtractThumbnailRequest{
		PlaybackURL: "http://127.0.0.1:8888/live/test/index.m3u8",
		ReadToken:   "token",
		OutputPath:  filepath.Join(tempDir, "out.jpg"),
		Width:       640,
		Height:      360,
		Timeout:     time.Second,
	})
	require.ErrorIs(t, err, ErrProcessStartFailed)
}

func TestCapture_ReleaseRejectsInvalidTempDirectory(t *testing.T) {
	tempDir := t.TempDir()
	otherDir := t.TempDir()
	cfg := loadTestConfig(t, map[string]string{
		"MEDIA_WORKER_TEMP_DIR": tempDir,
	})
	service := NewCaptureService(cfg, NewRunner(cfg))

	validSubdir := filepath.Join(tempDir, "thumbnail-"+uuid.NewString()+"-12345")
	require.NoError(t, os.MkdirAll(validSubdir, 0o700))

	cases := []CapturedThumbnail{
		{Directory: "", ExtractedThumbnail: ExtractedThumbnail{FilePath: filepath.Join(validSubdir, "thumbnail.jpg")}},
		{Directory: otherDir, ExtractedThumbnail: ExtractedThumbnail{FilePath: filepath.Join(otherDir, "thumbnail.jpg")}},
		{Directory: filepath.Join(tempDir, "not-thumbnail-dir"), ExtractedThumbnail: ExtractedThumbnail{FilePath: filepath.Join(tempDir, "not-thumbnail-dir", "thumbnail.jpg")}},
		{Directory: validSubdir, ExtractedThumbnail: ExtractedThumbnail{FilePath: filepath.Join(validSubdir, "other.jpg")}},
		{Directory: filepath.Join(tempDir, "..", filepath.Base(otherDir)), ExtractedThumbnail: ExtractedThumbnail{FilePath: filepath.Join(otherDir, "thumbnail.jpg")}},
	}
	for _, tc := range cases {
		require.ErrorIs(t, service.Release(tc), ErrInvalidTempDirectory)
	}
}
