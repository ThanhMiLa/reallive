//go:build integration

package processor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/ffmpeg"
	"reallive/media-worker/internal/storage"
)

func TestImageService_CapturesHLSUploadsToLocalStackS3AndCleansTempDir(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	hlsDir := t.TempDir()
	tempDir := t.TempDir()

	gen := exec.Command(
		"ffmpeg",
		"-hide_banner",
		"-loglevel", "error",
		"-f", "lavfi",
		"-i", "testsrc=size=320x240:rate=10",
		"-t", "2",
		"-c:v", "mpeg2video",
		"-f", "hls",
		"-hls_time", "1",
		"-hls_list_size", "0",
		filepath.Join(hlsDir, "index.m3u8"),
	)
	out, err := gen.CombinedOutput()
	require.NoError(t, err, "FFmpeg fixture failed: %s", string(out))

	const readToken = "test-jwt"
	hlsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+readToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		data, readErr := os.ReadFile(filepath.Join(hlsDir, filepath.Base(r.URL.Path)))
		if readErr != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer hlsServer.Close()

	const (
		accessKey = "test-access"
		secretKey = "test-secret-password"
		bucket    = "thumbnail-test"
		region    = "us-east-1"
	)

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "localstack/localstack:3.8.1",
			ExposedPorts: []string{"4566/tcp"},
			Env: map[string]string{
				"SERVICES":              "s3",
				"AWS_ACCESS_KEY_ID":     accessKey,
				"AWS_SECRET_ACCESS_KEY": secretKey,
			},
			WaitingFor: wait.ForHTTP("/_localstack/health").
				WithPort("4566/tcp").
				WithStartupTimeout(90 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	defer func() {
		termCtx, termCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer termCancel()
		_ = container.Terminate(termCtx)
	}()

	endpoint, err := container.PortEndpoint(ctx, "4566/tcp", "http")
	require.NoError(t, err)

	s3Client := s3.New(s3.Options{
		Region:                     region,
		BaseEndpoint:               &endpoint,
		Credentials:                credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		UsePathStyle:               true,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})

	_, err = s3Client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String(bucket),
	})
	require.NoError(t, err)

	cfg, err := config.LoadWorkerConfig(map[string]string{
		"MEDIA_WORKER_HLS_EDGE_BASE_URL":    hlsServer.URL,
		"MEDIA_WORKER_TEMP_DIR":             tempDir,
		"MEDIA_WORKER_R2_ENDPOINT":          endpoint,
		"MEDIA_WORKER_R2_REGION":            region,
		"MEDIA_WORKER_R2_BUCKET":            bucket,
		"MEDIA_WORKER_R2_ACCESS_KEY_ID":     accessKey,
		"MEDIA_WORKER_R2_SECRET_ACCESS_KEY": secretKey,
	})
	require.NoError(t, err)

	runner := ffmpeg.NewRunner(cfg)
	defer func() { _ = runner.Shutdown(context.Background()) }()
	capture := ffmpeg.NewCaptureService(cfg, runner)
	r2Storage := storage.NewR2Storage(cfg)
	defer func() { _ = r2Storage.Shutdown(context.Background()) }()

	service := NewImageService(capture, r2Storage)

	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	future := time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339Nano)

	stored, err := service.Create(ctx, contract.ThumbnailJobInput{
		JobID:         jobID,
		SessionID:     sessionID,
		PlaybackURL:   hlsServer.URL + "/live/" + sessionID + "/index.m3u8",
		ReadToken:     readToken,
		ReadExpiresAt: future,
		JobDeadlineAt: future,
	})
	require.NoError(t, err)

	expectedKey := "livestream-thumbnails/" + sessionID + "/" + jobID + ".jpg"
	assert.Equal(t, expectedKey, stored.ObjectKey)
	assert.Equal(t, contract.ContentTypeJPEG, stored.ContentType)
	assert.Greater(t, stored.SizeBytes, int64(0))
	assert.Equal(t, 640, stored.Width)
	assert.Equal(t, 360, stored.Height)

	getResp, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(stored.ObjectKey),
	})
	require.NoError(t, err)
	defer getResp.Body.Close()

	body, err := io.ReadAll(getResp.Body)
	require.NoError(t, err)
	assert.Equal(t, "image/jpeg", aws.ToString(getResp.ContentType))
	assert.Equal(t, stored.SizeBytes, int64(len(body)))
	require.GreaterOrEqual(t, len(body), 3)
	assert.Equal(t, []byte{0xff, 0xd8, 0xff}, body[:3])

	entries, err := os.ReadDir(tempDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "temp directory must be empty after completion")
}
