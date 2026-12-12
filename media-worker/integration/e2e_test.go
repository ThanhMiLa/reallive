//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"reallive/media-worker/internal/app"
	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

func TestFullMediaWorkerPipelineEndToEnd(t *testing.T) {
	ctx := context.Background()

	// 1. Start Redis 7.4 container
	redisContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7.4-alpine",
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForListeningPort("6379/tcp"),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisContainer.Terminate(ctx) })

	redisEndpoint, err := redisContainer.PortEndpoint(ctx, "6379/tcp", "")
	require.NoError(t, err)
	redisHost, redisPort, err := net.SplitHostPort(redisEndpoint)
	require.NoError(t, err)

	// 2. Start LocalStack S3 container
	s3Container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "localstack/localstack:3.8.1",
			ExposedPorts: []string{"4566/tcp"},
			Env: map[string]string{
				"SERVICES":              "s3",
				"AWS_ACCESS_KEY_ID":     "e2e-access",
				"AWS_SECRET_ACCESS_KEY": "e2e-secret",
			},
			WaitingFor: wait.ForHTTP("/_localstack/health").WithPort("4566/tcp").WithStartupTimeout(90 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s3Container.Terminate(ctx) })

	s3Endpoint, err := s3Container.PortEndpoint(ctx, "4566/tcp", "http")
	require.NoError(t, err)
	bucket := "e2e-thumbnails"

	s3Client := s3.New(s3.Options{
		Region:                     "us-east-1",
		BaseEndpoint:               aws.String(s3Endpoint),
		Credentials:                credentials.NewStaticCredentialsProvider("e2e-access", "e2e-secret", ""),
		UsePathStyle:               true,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	_, err = s3Client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	require.NoError(t, err)

	// 3. Generate HLS stream with local ffmpeg and serve behind Bearer auth
	hlsDir := t.TempDir()
	genCmd := exec.Command(
		"ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10",
		"-t", "2", "-c:v", "mpeg2video",
		"-f", "hls", "-hls_time", "1", "-hls_list_size", "0",
		filepath.Join(hlsDir, "index.m3u8"),
	)
	out, err := genCmd.CombinedOutput()
	require.NoError(t, err, "ffmpeg fixture generation failed: %s", string(out))

	readToken := "e2e-worker-read-jwt-token"
	hlsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+readToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		file := filepath.Base(r.URL.Path)
		data, readErr := os.ReadFile(filepath.Join(hlsDir, file))
		if readErr != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	t.Cleanup(hlsServer.Close)

	// 4. Mock Stream Service callback endpoint
	var cbMu sync.Mutex
	var callbacks []contract.ThumbnailResult
	cbReceived := make(chan contract.ThumbnailResult, 2)
	callbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/stream/internal/api/thumbnail-results" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var payload contract.ThumbnailResult
		if decErr := json.NewDecoder(r.Body).Decode(&payload); decErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		cbMu.Lock()
		callbacks = append(callbacks, payload)
		cbMu.Unlock()
		cbReceived <- payload

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"outcome":"APPLIED"}`))
	}))
	t.Cleanup(callbackServer.Close)

	// 5. Boot complete wired Go media-worker app
	workerTempDir := t.TempDir()
	cfg, err := config.LoadWorkerConfig(map[string]string{
		"NODE_ENV":                          "test",
		"REDIS_HOST":                        redisHost,
		"REDIS_PORT":                        redisPort,
		"MEDIA_WORKER_QUEUE_PREFIX":         "e2e-queue-" + uuid.NewString(),
		"MEDIA_WORKER_PROCESSOR_ENABLED":    "true",
		"MEDIA_WORKER_HLS_EDGE_BASE_URL":    hlsServer.URL,
		"MEDIA_WORKER_TEMP_DIR":             workerTempDir,
		"MEDIA_WORKER_R2_ENDPOINT":          s3Endpoint,
		"MEDIA_WORKER_R2_REGION":            "us-east-1",
		"MEDIA_WORKER_R2_BUCKET":            bucket,
		"MEDIA_WORKER_R2_ACCESS_KEY_ID":     "e2e-access",
		"MEDIA_WORKER_R2_SECRET_ACCESS_KEY": "e2e-secret",
		"STREAM_SERVICE_BASE_URL":           callbackServer.URL,
	})
	require.NoError(t, err)

	application, err := app.New(cfg)
	require.NoError(t, err)
	require.NoError(t, application.Start("127.0.0.1:0"))
	t.Cleanup(func() { _ = application.Shutdown(context.Background()) })

	workerBaseURL := "http://" + application.Addr()

	// 6. Check readiness
	require.Eventually(t, func() bool {
		resp, reqErr := http.Get(workerBaseURL + "/health/ready")
		if reqErr != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond)

	// 7. Submit batch HTTP request
	jobID := uuid.NewString()
	sessionID := uuid.NewString()
	expiresAt := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339)
	deadlineAt := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339)

	reqBody, err := json.Marshal(contract.ThumbnailJobsBatchRequest{
		Jobs: []contract.ThumbnailJobInput{
			{
				JobID:         jobID,
				SessionID:     sessionID,
				PlaybackURL:   fmt.Sprintf("%s/live/%s/index.m3u8", hlsServer.URL, sessionID),
				ReadToken:     readToken,
				ReadExpiresAt: expiresAt,
				JobDeadlineAt: deadlineAt,
			},
		},
	})
	require.NoError(t, err)

	resp, err := http.Post(
		workerBaseURL+"/internal/api/thumbnail-jobs/batch",
		"application/json",
		bytes.NewReader(reqBody),
	)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	var accepted contract.ThumbnailBatchAcceptedResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&accepted))
	assert.Equal(t, []string{jobID}, accepted.AcceptedJobIDs)
	assert.Empty(t, accepted.RejectedJobs)

	// 8. Await callback delivery
	var cbResult contract.ThumbnailResult
	select {
	case cbResult = <-cbReceived:
	case <-time.After(25 * time.Second):
		t.Fatal("timed out waiting for thumbnail callback")
	}

	expectedKey := fmt.Sprintf("livestream-thumbnails/%s/%s.jpg", sessionID, jobID)
	assert.Equal(t, jobID, cbResult.JobID)
	assert.Equal(t, sessionID, cbResult.SessionID)
	assert.Equal(t, expectedKey, cbResult.ObjectKey)
	assert.Equal(t, "image/jpeg", cbResult.ContentType)
	assert.Equal(t, 640, cbResult.Width)
	assert.Equal(t, 360, cbResult.Height)
	assert.Greater(t, cbResult.SizeBytes, int64(100))

	// 9. Verify uploaded JPEG in S3
	objOut, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(expectedKey),
	})
	require.NoError(t, err)
	defer objOut.Body.Close()

	jpegBytes, err := io.ReadAll(objOut.Body)
	require.NoError(t, err)
	assert.Equal(t, int(cbResult.SizeBytes), len(jpegBytes))
	require.GreaterOrEqual(t, len(jpegBytes), 3)
	assert.Equal(t, []byte{0xff, 0xd8, 0xff}, jpegBytes[:3])

	// 10. Verify temp directory was cleaned up and shutdown succeeds cleanly
	entries, err := os.ReadDir(workerTempDir)
	require.NoError(t, err)
	assert.Empty(t, entries)

	require.NoError(t, application.Shutdown(context.Background()))
}
