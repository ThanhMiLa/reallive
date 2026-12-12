package storage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

type mockS3Server struct {
	server      *httptest.Server
	mu          sync.Mutex
	mode        string
	requests    atomic.Int32
	lastPath    string
	lastType    string
	lastBody    []byte
	requestSeen chan struct{}
	unblock     chan struct{}
}

func newMockS3Server(t *testing.T) *mockS3Server {
	t.Helper()
	m := &mockS3Server{
		mode:        "ok",
		requestSeen: make(chan struct{}, 16),
		unblock:     make(chan struct{}),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.requests.Add(1)
		m.mu.Lock()
		m.lastPath = r.URL.Path
		m.lastType = r.Header.Get("Content-Type")
		m.lastBody = body
		mode := m.mode
		m.mu.Unlock()

		select {
		case m.requestSeen <- struct{}{}:
		default:
		}

		switch mode {
		case "hang":
			select {
			case <-r.Context().Done():
			case <-m.unblock:
			}
		case "fail":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.Header().Set("ETag", `"test"`)
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(func() {
		close(m.unblock)
		m.server.Close()
	})
	return m
}

func (m *mockS3Server) setMode(mode string) {
	m.mu.Lock()
	m.mode = mode
	m.mu.Unlock()
}

func r2TestConfig(t *testing.T, endpoint string) config.WorkerConfig {
	t.Helper()
	cfg, err := config.LoadWorkerConfig(map[string]string{
		"MEDIA_WORKER_R2_ENDPOINT":          endpoint,
		"MEDIA_WORKER_R2_BUCKET":            "test-bucket",
		"MEDIA_WORKER_R2_ACCESS_KEY_ID":     "example-access-key",
		"MEDIA_WORKER_R2_SECRET_ACCESS_KEY": "super-secret-r2-key-do-not-leak",
	})
	require.NoError(t, err)
	return cfg
}

func createSampleJPEG(t *testing.T, dir string) (UploadThumbnailRequest, []byte) {
	t.Helper()
	data := []byte{0xff, 0xd8, 0xff, 0x01, 0x02, 0x03, 0xff, 0xd9}
	filePath := filepath.Join(dir, uuid.NewString()+".jpg")
	require.NoError(t, os.WriteFile(filePath, data, 0o600))
	return UploadThumbnailRequest{
		SessionID: uuid.NewString(),
		JobID:     uuid.NewString(),
		FilePath:  filePath,
		Width:     640,
		Height:    360,
		SizeBytes: int64(len(data)),
	}, data
}

func TestR2Storage_UploadsExactBytesKeyAndContentType(t *testing.T) {
	mock := newMockS3Server(t)
	storage := NewR2Storage(r2TestConfig(t, mock.server.URL))
	t.Cleanup(func() { _ = storage.Shutdown(context.Background()) })

	req, expectedBytes := createSampleJPEG(t, t.TempDir())
	stored, err := storage.Upload(context.Background(), req)
	require.NoError(t, err)

	expectedKey := "livestream-thumbnails/" + req.SessionID + "/" + req.JobID + ".jpg"
	assert.Equal(t, expectedKey, stored.ObjectKey)
	assert.Equal(t, contract.ContentTypeJPEG, stored.ContentType)
	assert.Equal(t, int64(len(expectedBytes)), stored.SizeBytes)
	assert.Equal(t, 640, stored.Width)
	assert.Equal(t, 360, stored.Height)

	mock.mu.Lock()
	assert.Equal(t, "/test-bucket/"+expectedKey, mock.lastPath)
	assert.Equal(t, "image/jpeg", mock.lastType)
	assert.Equal(t, expectedBytes, mock.lastBody)
	mock.mu.Unlock()
	assert.Equal(t, int32(1), mock.requests.Load())
}

func TestR2Storage_DoesNotRetryFailedUploadsAndHidesSecrets(t *testing.T) {
	mock := newMockS3Server(t)
	mock.setMode("fail")
	storage := NewR2Storage(r2TestConfig(t, mock.server.URL))
	t.Cleanup(func() { _ = storage.Shutdown(context.Background()) })

	req, _ := createSampleJPEG(t, t.TempDir())
	_, err := storage.Upload(context.Background(), req)
	require.ErrorIs(t, err, ErrR2UploadFailed)
	assert.NotContains(t, err.Error(), "super-secret-r2-key-do-not-leak")
	assert.NotContains(t, err.Error(), "example-access-key")
	assert.Equal(t, int32(1), mock.requests.Load())
}

func TestR2Storage_AbortsStalledUploadOnTimeout(t *testing.T) {
	mock := newMockS3Server(t)
	mock.setMode("hang")
	storage := NewR2Storage(r2TestConfig(t, mock.server.URL))
	t.Cleanup(func() { _ = storage.Shutdown(context.Background()) })

	req, _ := createSampleJPEG(t, t.TempDir())
	req.Timeout = 250 * time.Millisecond

	_, err := storage.Upload(context.Background(), req)
	require.ErrorIs(t, err, ErrUploadTimeout)
	assert.Equal(t, int32(1), mock.requests.Load())
}

func TestR2Storage_RejectsSymlinkSizeMismatchAndNonJPEGMagic(t *testing.T) {
	mock := newMockS3Server(t)
	storage := NewR2Storage(r2TestConfig(t, mock.server.URL))
	t.Cleanup(func() { _ = storage.Shutdown(context.Background()) })

	dir := t.TempDir()
	req, _ := createSampleJPEG(t, dir)

	// Size mismatch
	badSize := req
	badSize.SizeBytes = req.SizeBytes + 1
	_, err := storage.Upload(context.Background(), badSize)
	require.ErrorIs(t, err, ErrInvalidUploadInput)

	// Symlink rejection
	linkPath := filepath.Join(dir, uuid.NewString()+".jpg")
	require.NoError(t, os.Symlink(req.FilePath, linkPath))
	symlinkReq := req
	symlinkReq.FilePath = linkPath
	_, err = storage.Upload(context.Background(), symlinkReq)
	require.ErrorIs(t, err, ErrUploadFileReadFailed)

	// Non-JPEG magic bytes rejection
	nonJPEGPath := filepath.Join(dir, uuid.NewString()+".jpg")
	nonJPEGBytes := []byte("not-a-jpeg-image")
	require.NoError(t, os.WriteFile(nonJPEGPath, nonJPEGBytes, 0o600))
	nonJPEGReq := req
	nonJPEGReq.FilePath = nonJPEGPath
	nonJPEGReq.SizeBytes = int64(len(nonJPEGBytes))
	_, err = storage.Upload(context.Background(), nonJPEGReq)
	require.ErrorIs(t, err, ErrInvalidUploadInput)

	// Invalid UUID / negative timeout
	badUUID := req
	badUUID.JobID = "not-a-uuid"
	_, err = storage.Upload(context.Background(), badUUID)
	require.ErrorIs(t, err, ErrInvalidUploadInput)

	negTimeout := req
	negTimeout.Timeout = -time.Second
	_, err = storage.Upload(context.Background(), negTimeout)
	require.ErrorIs(t, err, ErrUploadTimeout)

	assert.Equal(t, int32(0), mock.requests.Load())
}

func TestR2Storage_RejectsUnconfiguredStorage(t *testing.T) {
	cfg, err := config.LoadWorkerConfig(map[string]string{})
	require.NoError(t, err)
	storage := NewR2Storage(cfg)
	t.Cleanup(func() { _ = storage.Shutdown(context.Background()) })

	req, _ := createSampleJPEG(t, t.TempDir())
	_, err = storage.Upload(context.Background(), req)
	require.ErrorIs(t, err, ErrR2NotConfigured)
}

func TestR2Storage_ExternalCancellationAndShutdownAbortInFlightUpload(t *testing.T) {
	mock := newMockS3Server(t)
	mock.setMode("hang")
	storage := NewR2Storage(r2TestConfig(t, mock.server.URL))

	req, _ := createSampleJPEG(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := storage.Upload(ctx, req)
		errCh <- err
	}()

	select {
	case <-mock.requestSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("upload did not reach server")
	}
	cancel()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, ErrUploadAborted)
	case <-time.After(3 * time.Second):
		t.Fatal("upload did not abort after context cancellation")
	}

	// Shutdown abort test
	req2, _ := createSampleJPEG(t, t.TempDir())
	errCh2 := make(chan error, 1)
	go func() {
		_, err := storage.Upload(context.Background(), req2)
		errCh2 <- err
	}()

	select {
	case <-mock.requestSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("second upload did not reach server")
	}

	require.NoError(t, storage.Shutdown(context.Background()))

	select {
	case err := <-errCh2:
		require.ErrorIs(t, err, ErrUploadAborted)
	case <-time.After(3 * time.Second):
		t.Fatal("upload did not abort on Shutdown")
	}

	// Subsequent uploads rejected after Shutdown
	_, err := storage.Upload(context.Background(), req2)
	require.ErrorIs(t, err, ErrUploadAborted)
}
