//go:build integration

package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/contract"
)

func resolveWorkerDockerImage(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found")
	}
	for _, candidate := range []string{"reallive-media-worker:0.1.0", "reallive-media-worker"} {
		if err := exec.Command("docker", "image", "inspect", candidate).Run(); err == nil {
			return candidate
		}
	}
	t.Skip("reallive-media-worker image not built yet")
	return ""
}

func startPortraitHLSServer(t *testing.T, token string, stallHitCh chan<- struct{}) (string, func()) {
	t.Helper()
	hlsDir := t.TempDir()
	genCmd := exec.Command(
		"ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=240x480:rate=10",
		"-t", "2", "-c:v", "mpeg2video",
		"-f", "hls", "-hls_time", "1", "-hls_list_size", "0",
		filepath.Join(hlsDir, "index.m3u8"),
	)
	out, err := genCmd.CombinedOutput()
	require.NoError(t, err, "ffmpeg portrait fixture failed: %s", string(out))

	ln, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port

	release := make(chan struct{})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if stallHitCh != nil {
				select {
				case stallHitCh <- struct{}{}:
				default:
				}
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			data, readErr := os.ReadFile(filepath.Join(hlsDir, filepath.Base(r.URL.Path)))
			if readErr != nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		}),
	}
	go func() { _ = srv.Serve(ln) }()

	cleanup := func() {
		close(release)
		_ = srv.Close()
	}
	return fmt.Sprintf("http://host.docker.internal:%d", port), cleanup
}

func TestDockerContainerFFmpegCaptureCLI(t *testing.T) {
	image := resolveWorkerDockerImage(t)
	const token = "docker-fixture-token"
	origin, cleanup := startPortraitHLSServer(t, token, nil)
	t.Cleanup(cleanup)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	future := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339)

	jobJSON, err := json.Marshal(contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   fmt.Sprintf("%s/live/%s/index.m3u8", origin, sessionID),
		ReadToken:     token,
		ReadExpiresAt: future,
		JobDeadlineAt: future,
	})
	require.NoError(t, err)

	dockerCmd := exec.Command(
		"docker", "run", "--rm", "-i",
		"--add-host=host.docker.internal:host-gateway",
		"-e", "MEDIA_WORKER_HLS_EDGE_BASE_URL="+origin,
		"-e", "MEDIA_WORKER_FFMPEG_TIMEOUT_MS=60000",
		"-e", "MEDIA_WORKER_JOB_DEADLINE_SECONDS=120",
		"-e", "MEDIA_WORKER_READ_TOKEN_TTL_SECONDS=300",
		image,
		"/app/media-worker", "capture-cli",
	)
	dockerCmd.Stdin = bytes.NewReader(jobJSON)
	var stdout, stderr bytes.Buffer
	dockerCmd.Stdout = &stdout
	dockerCmd.Stderr = &stderr

	err = dockerCmd.Run()
	require.NoError(t, err, "docker capture-cli failed: stderr=%s", stderr.String())

	var parsed struct {
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		SizeBytes   int64  `json:"sizeBytes"`
		ContentType string `json:"contentType"`
		Kept        bool   `json:"kept"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &parsed))
	assert.Equal(t, 640, parsed.Width)
	assert.Equal(t, 360, parsed.Height)
	assert.Equal(t, "image/jpeg", parsed.ContentType)
	assert.Greater(t, parsed.SizeBytes, int64(100))
	assert.False(t, parsed.Kept)
}

func TestDockerContainerSIGKILLStopsActiveFFmpeg(t *testing.T) {
	image := resolveWorkerDockerImage(t)
	const token = "docker-sigkill-token"
	stallHitCh := make(chan struct{}, 1)
	origin, cleanup := startPortraitHLSServer(t, token, stallHitCh)
	t.Cleanup(cleanup)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	future := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339)

	jobJSON, err := json.Marshal(contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   fmt.Sprintf("%s/live/%s/index.m3u8", origin, sessionID),
		ReadToken:     token,
		ReadExpiresAt: future,
		JobDeadlineAt: future,
	})
	require.NoError(t, err)

	containerName := "media-worker-sigkill-" + uuid.NewString()[:8]
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", containerName).Run()
	})

	// Run capture-cli inside the container reading the job JSON from stdin while
	// keeping stdin closed immediately after writing the JSON payload.
	dockerCmd := exec.Command(
		"docker", "run", "-i",
		"--name", containerName,
		"--add-host=host.docker.internal:host-gateway",
		"-e", "MEDIA_WORKER_HLS_EDGE_BASE_URL="+origin,
		"-e", "MEDIA_WORKER_FFMPEG_TIMEOUT_MS=60000",
		"-e", "MEDIA_WORKER_JOB_DEADLINE_SECONDS=120",
		"-e", "MEDIA_WORKER_READ_TOKEN_TTL_SECONDS=300",
		image,
		"/app/media-worker", "capture-cli",
	)
	dockerCmd.Stdin = bytes.NewReader(jobJSON)
	require.NoError(t, dockerCmd.Start())

	select {
	case <-stallHitCh:
	case <-time.After(15 * time.Second):
		_ = exec.Command("docker", "kill", containerName).Run()
		t.Fatal("timed out waiting for ffmpeg inside container to contact HLS server")
	}

	topOut, err := exec.Command("docker", "top", containerName).CombinedOutput()
	require.NoError(t, err, "docker top failed: %s", string(topOut))
	assert.Contains(t, string(topOut), "ffmpeg")

	killOut, err := exec.Command("docker", "kill", "--signal=KILL", containerName).CombinedOutput()
	require.NoError(t, err, "docker kill failed: %s", string(killOut))

	_ = dockerCmd.Wait()

	require.Eventually(t, func() bool {
		inspectOut, inspectErr := exec.Command(
			"docker", "inspect", "--format", "{{.State.Running}} {{.State.ExitCode}}", containerName,
		).CombinedOutput()
		if inspectErr != nil {
			return false
		}
		return strings.TrimSpace(string(inspectOut)) == "false 137"
	}, 5*time.Second, 50*time.Millisecond)
}
