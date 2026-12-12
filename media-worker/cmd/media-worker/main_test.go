package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/storage"
)

func generateTestHLS(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(
		"ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10",
		"-t", "2", "-c:v", "mpeg2video",
		"-f", "hls", "-hls_time", "1", "-hls_list_size", "0",
		filepath.Join(dir, "index.m3u8"),
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "ffmpeg fixture generation failed: %s", string(out))
	return dir
}

func startAuthHLSServer(t *testing.T, hlsDir, token string, hang bool, hitCh chan<- struct{}) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if hitCh != nil {
			select {
			case hitCh <- struct{}{}:
			default:
			}
		}
		if hang {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		data, err := os.ReadFile(filepath.Join(hlsDir, filepath.Base(r.URL.Path)))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	t.Cleanup(func() {
		close(release)
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv
}

func runWithStdio(t *testing.T, stdinData []byte, fn func() int) (int, string, string) {
	t.Helper()

	origIn, origOut, origErr := os.Stdin, os.Stdout, os.Stderr
	t.Cleanup(func() {
		os.Stdin, os.Stdout, os.Stderr = origIn, origOut, origErr
	})

	inR, inW, err := os.Pipe()
	require.NoError(t, err)
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	errR, errW, err := os.Pipe()
	require.NoError(t, err)

	os.Stdin = inR
	os.Stdout = outW
	os.Stderr = errW

	go func() {
		_, _ = inW.Write(stdinData)
		_ = inW.Close()
	}()

	var outBuf, errBuf bytes.Buffer
	outDone := make(chan struct{})
	errDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&outBuf, outR)
		close(outDone)
	}()
	go func() {
		_, _ = io.Copy(&errBuf, errR)
		close(errDone)
	}()

	code := fn()

	_ = outW.Close()
	_ = errW.Close()
	_ = inR.Close()
	<-outDone
	<-errDone
	_ = outR.Close()
	_ = errR.Close()

	return code, outBuf.String(), errBuf.String()
}

func buildCLIBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "media-worker-test-bin")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go build failed: %s", string(out))
	return binPath
}

func TestRunHealthcheckSubcommand(t *testing.T) {
	statusReady := http.StatusServiceUnavailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health/live":
			w.WriteHeader(http.StatusOK)
		case "/health/ready":
			w.WriteHeader(statusReady)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	parsed, err := url.Parse(srv.URL)
	require.NoError(t, err)
	t.Setenv("PORT", parsed.Port())

	assert.Equal(t, 0, run([]string{"healthcheck"}))
	assert.Equal(t, 1, run([]string{"healthcheck", "--ready"}))

	statusReady = http.StatusOK
	assert.Equal(t, 0, run([]string{"healthcheck", "--ready"}))

	t.Setenv("PORT", "invalid-port")
	assert.Equal(t, 1, run([]string{"healthcheck"}))

	// Closed local port -> connection error -> exit 1
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	t.Setenv("PORT", strconv.Itoa(closedPort))
	assert.Equal(t, 1, run([]string{"healthcheck"}))
}

func TestReadCLIJobFromStdinLimitsAndValidation(t *testing.T) {
	origStdin := os.Stdin
	t.Cleanup(func() { os.Stdin = origStdin })

	t.Run("rejects malformed JSON", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		_, _ = w.WriteString("{bad-json")
		_ = w.Close()
		os.Stdin = r

		_, err = readCLIJobFromStdin()
		require.Error(t, err)
		assert.Equal(t, "INVALID_INPUT", err.Error())
	})

	t.Run("rejects oversized stdin above 262144 bytes", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		go func() {
			_, _ = w.Write(bytes.Repeat([]byte("a"), maxCLIStdinBytes+10))
			_ = w.Close()
		}()
		os.Stdin = r

		_, err = readCLIJobFromStdin()
		require.Error(t, err)
		assert.Equal(t, "INPUT_TOO_LARGE", err.Error())
	})

	t.Run("parses valid job input", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		payload := `{"jobId":"11111111-1111-4111-8111-111111111111","sessionId":"22222222-2222-4222-8222-222222222222","playbackUrl":"http://media-edge:8888/live/22222222-2222-4222-8222-222222222222/index.m3u8","readToken":"tok","readExpiresAt":"2030-01-15T10:05:00Z","jobDeadlineAt":"2030-01-15T10:04:00Z"}`
		_, _ = strings.NewReader(payload).WriteTo(w)
		_ = w.Close()
		os.Stdin = r

		job, err := readCLIJobFromStdin()
		require.NoError(t, err)
		assert.Equal(t, "11111111-1111-4111-8111-111111111111", job.JobID)
	})
}

func TestRunCaptureCLIInProcess(t *testing.T) {
	hlsDir := generateTestHLS(t)
	const token = "cli-test-token"
	hlsSrv := startAuthHLSServer(t, hlsDir, token, false, nil)
	tempDir := t.TempDir()

	t.Setenv("MEDIA_WORKER_HLS_EDGE_BASE_URL", hlsSrv.URL)
	t.Setenv("MEDIA_WORKER_TEMP_DIR", tempDir)

	makeJob := func() []byte {
		sessionID := uuid.NewString()
		future := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339)
		raw, err := json.Marshal(contract.ThumbnailJobInput{
			JobID:         uuid.NewString(),
			SessionID:     sessionID,
			PlaybackURL:   fmt.Sprintf("%s/live/%s/index.m3u8", hlsSrv.URL, sessionID),
			ReadToken:     token,
			ReadExpiresAt: future,
			JobDeadlineAt: future,
		})
		require.NoError(t, err)
		return raw
	}

	t.Run("captures and cleans temp output by default", func(t *testing.T) {
		code, stdout, stderr := runWithStdio(t, makeJob(), func() int {
			return run([]string{"capture-cli"})
		})
		assert.Equal(t, 0, code, "stderr=%s", stderr)

		var out captureCLIOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &out))
		assert.False(t, out.Kept)
		assert.Equal(t, 640, out.Width)
		assert.Equal(t, 360, out.Height)
		assert.Equal(t, "image/jpeg", out.ContentType)
		_, statErr := os.Stat(out.FilePath)
		assert.True(t, os.IsNotExist(statErr))
	})

	t.Run("captures and keeps temp output with --keep-output", func(t *testing.T) {
		code, stdout, stderr := runWithStdio(t, makeJob(), func() int {
			return run([]string{"capture-cli", "--keep-output"})
		})
		assert.Equal(t, 0, code, "stderr=%s", stderr)

		var out captureCLIOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &out))
		assert.True(t, out.Kept)
		info, statErr := os.Stat(out.FilePath)
		require.NoError(t, statErr)
		assert.Equal(t, out.SizeBytes, info.Size())
	})

	t.Run("returns INVALID_INPUT on bad JSON", func(t *testing.T) {
		code, _, stderr := runWithStdio(t, []byte("not-json"), func() int {
			return run([]string{"capture-cli"})
		})
		assert.Equal(t, 1, code)
		assert.Equal(t, "INVALID_INPUT", strings.TrimSpace(stderr))
	})

	t.Run("returns INVALID_JOB on disallowed URL", func(t *testing.T) {
		raw, _ := json.Marshal(contract.ThumbnailJobInput{
			JobID:         uuid.NewString(),
			SessionID:     uuid.NewString(),
			PlaybackURL:   "http://evil.example/live/x/index.m3u8",
			ReadToken:     token,
			ReadExpiresAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
			JobDeadlineAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
		})
		code, _, stderr := runWithStdio(t, raw, func() int {
			return run([]string{"capture-cli"})
		})
		assert.Equal(t, 1, code)
		assert.Equal(t, "INVALID_JOB", strings.TrimSpace(stderr))
	})
}

func TestRunCaptureUploadCLIInProcess(t *testing.T) {
	hlsDir := generateTestHLS(t)
	const token = "cli-upload-token"
	hlsSrv := startAuthHLSServer(t, hlsDir, token, false, nil)
	tempDir := t.TempDir()

	var uploadedKey string
	var uploadedBytes []byte
	r2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploadedKey = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		uploadedBytes = body
		w.Header().Set("ETag", `"cli-test"`)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r2Srv.Close)

	makeJob := func() (contract.ThumbnailJobInput, []byte) {
		sessionID := uuid.NewString()
		jobID := uuid.NewString()
		future := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339)
		job := contract.ThumbnailJobInput{
			JobID:         jobID,
			SessionID:     sessionID,
			PlaybackURL:   fmt.Sprintf("%s/live/%s/index.m3u8", hlsSrv.URL, sessionID),
			ReadToken:     token,
			ReadExpiresAt: future,
			JobDeadlineAt: future,
		}
		raw, err := json.Marshal(job)
		require.NoError(t, err)
		return job, raw
	}

	t.Run("fails with R2_NOT_CONFIGURED when R2 env vars are absent", func(t *testing.T) {
		t.Setenv("MEDIA_WORKER_HLS_EDGE_BASE_URL", hlsSrv.URL)
		t.Setenv("MEDIA_WORKER_TEMP_DIR", tempDir)
		t.Setenv("MEDIA_WORKER_R2_ENDPOINT", "")
		t.Setenv("MEDIA_WORKER_R2_BUCKET", "")
		t.Setenv("MEDIA_WORKER_R2_ACCESS_KEY_ID", "")
		t.Setenv("MEDIA_WORKER_R2_SECRET_ACCESS_KEY", "")

		_, raw := makeJob()
		code, _, stderr := runWithStdio(t, raw, func() int {
			return run([]string{"capture-upload-cli"})
		})
		assert.Equal(t, 1, code)
		assert.Equal(t, "R2_NOT_CONFIGURED", strings.TrimSpace(stderr))
	})

	t.Run("captures, uploads to R2, and cleans temp dir", func(t *testing.T) {
		t.Setenv("MEDIA_WORKER_HLS_EDGE_BASE_URL", hlsSrv.URL)
		t.Setenv("MEDIA_WORKER_TEMP_DIR", tempDir)
		t.Setenv("MEDIA_WORKER_R2_ENDPOINT", r2Srv.URL)
		t.Setenv("MEDIA_WORKER_R2_BUCKET", "test-bucket")
		t.Setenv("MEDIA_WORKER_R2_ACCESS_KEY_ID", "example")
		t.Setenv("MEDIA_WORKER_R2_SECRET_ACCESS_KEY", "example-secret")

		job, raw := makeJob()
		code, stdout, stderr := runWithStdio(t, raw, func() int {
			return run([]string{"capture-upload-cli"})
		})
		assert.Equal(t, 0, code, "stderr=%s", stderr)

		var stored storage.StoredThumbnail
		require.NoError(t, json.Unmarshal([]byte(stdout), &stored))
		expectedKey := fmt.Sprintf("livestream-thumbnails/%s/%s.jpg", job.SessionID, job.JobID)
		assert.Equal(t, expectedKey, stored.ObjectKey)
		assert.Equal(t, "/test-bucket/"+expectedKey, uploadedKey)
		assert.Equal(t, int64(len(uploadedBytes)), stored.SizeBytes)
		require.GreaterOrEqual(t, len(uploadedBytes), 3)
		assert.Equal(t, []byte{0xff, 0xd8, 0xff}, uploadedBytes[:3])

		entries, err := os.ReadDir(tempDir)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})
}

func TestRunServerInvalidConfigFailsFastWithoutSecretLeak(t *testing.T) {
	const secret = "super-secret-r2-key-should-not-leak-987654"
	t.Setenv("MEDIA_WORKER_MAX_BATCH_SIZE", "0")
	t.Setenv("MEDIA_WORKER_R2_SECRET_ACCESS_KEY", secret)

	code, _, stderr := runWithStdio(t, nil, func() int {
		return run(nil)
	})
	assert.Equal(t, 1, code)
	assert.NotContains(t, stderr, secret)
}

func TestBinarySubprocessSIGTERMBehavior(t *testing.T) {
	binPath := buildCLIBinary(t)
	hlsDir := generateTestHLS(t)

	t.Run("capture-cli exits 143 with CAPTURE_ABORTED and cleans temp dir on SIGTERM", func(t *testing.T) {
		hitCh := make(chan struct{}, 1)
		hangHLS := startAuthHLSServer(t, hlsDir, "term-token", true, hitCh)
		tempDir := t.TempDir()
		sessionID := uuid.NewString()
		jobID := uuid.NewString()
		future := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339)

		payload, err := json.Marshal(contract.ThumbnailJobInput{
			JobID:         jobID,
			SessionID:     sessionID,
			PlaybackURL:   fmt.Sprintf("%s/live/%s/index.m3u8", hangHLS.URL, sessionID),
			ReadToken:     "term-token",
			ReadExpiresAt: future,
			JobDeadlineAt: future,
		})
		require.NoError(t, err)

		cmd := exec.Command(binPath, "capture-cli")
		cmd.Env = append(os.Environ(),
			"MEDIA_WORKER_HLS_EDGE_BASE_URL="+hangHLS.URL,
			"MEDIA_WORKER_TEMP_DIR="+tempDir,
		)
		cmd.Stdin = bytes.NewReader(payload)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr

		require.NoError(t, cmd.Start())
		select {
		case <-hitCh:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("timed out waiting for ffmpeg request")
		}

		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		waitErr := cmd.Wait()
		var exitErr *exec.ExitError
		require.ErrorAs(t, waitErr, &exitErr)
		assert.Equal(t, 143, exitErr.ExitCode())
		assert.Contains(t, stderr.String(), "CAPTURE_ABORTED")

		entries, err := os.ReadDir(tempDir)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	t.Run("capture-upload-cli exits 143 with UPLOAD_ABORTED and cleans temp dir on SIGTERM", func(t *testing.T) {
		hlsSrv := startAuthHLSServer(t, hlsDir, "upload-term-token", false, nil)
		var uploadHits atomic.Int32
		uploadHitCh := make(chan struct{}, 1)
		releaseR2 := make(chan struct{})
		hangR2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			uploadHits.Add(1)
			select {
			case uploadHitCh <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-releaseR2:
			}
		}))
		t.Cleanup(func() {
			close(releaseR2)
			hangR2.CloseClientConnections()
			hangR2.Close()
		})

		tempDir := t.TempDir()
		sessionID := uuid.NewString()
		jobID := uuid.NewString()
		future := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339)

		payload, err := json.Marshal(contract.ThumbnailJobInput{
			JobID:         jobID,
			SessionID:     sessionID,
			PlaybackURL:   fmt.Sprintf("%s/live/%s/index.m3u8", hlsSrv.URL, sessionID),
			ReadToken:     "upload-term-token",
			ReadExpiresAt: future,
			JobDeadlineAt: future,
		})
		require.NoError(t, err)

		cmd := exec.Command(binPath, "capture-upload-cli")
		cmd.Env = append(os.Environ(),
			"MEDIA_WORKER_HLS_EDGE_BASE_URL="+hlsSrv.URL,
			"MEDIA_WORKER_TEMP_DIR="+tempDir,
			"MEDIA_WORKER_R2_ENDPOINT="+hangR2.URL,
			"MEDIA_WORKER_R2_BUCKET=test-bucket",
			"MEDIA_WORKER_R2_ACCESS_KEY_ID=example",
			"MEDIA_WORKER_R2_SECRET_ACCESS_KEY=example-secret",
		)
		cmd.Stdin = bytes.NewReader(payload)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr

		require.NoError(t, cmd.Start())
		select {
		case <-uploadHitCh:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("timed out waiting for hanging R2 upload")
		}

		assert.Equal(t, int32(1), uploadHits.Load())
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		waitErr := cmd.Wait()
		var exitErr *exec.ExitError
		require.ErrorAs(t, waitErr, &exitErr)
		assert.Equal(t, 143, exitErr.ExitCode())
		assert.Contains(t, stderr.String(), "UPLOAD_ABORTED")

		entries, err := os.ReadDir(tempDir)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	t.Run("server mode serves /health/live and exits 0 cleanly on SIGTERM", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		freePort := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()

		cmd := exec.Command(binPath)
		cmd.Env = append(os.Environ(),
			"PORT="+strconv.Itoa(freePort),
			"MEDIA_WORKER_PROCESSOR_ENABLED=false",
			"MEDIA_WORKER_SHUTDOWN_TIMEOUT_MS=5000",
		)
		require.NoError(t, cmd.Start())

		liveURL := fmt.Sprintf("http://127.0.0.1:%d/health/live", freePort)
		require.Eventually(t, func() bool {
			resp, reqErr := http.Get(liveURL)
			if reqErr != nil {
				return false
			}
			_ = resp.Body.Close()
			return resp.StatusCode == http.StatusOK
		}, 5*time.Second, 50*time.Millisecond)

		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, cmd.Wait())
	})
}
