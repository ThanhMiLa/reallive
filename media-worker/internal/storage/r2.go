package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

var (
	ErrR2NotConfigured      = errors.New("R2_NOT_CONFIGURED")
	ErrUploadAborted        = errors.New("UPLOAD_ABORTED")
	ErrInvalidUploadInput   = errors.New("INVALID_UPLOAD_INPUT")
	ErrUploadTimeout        = errors.New("UPLOAD_TIMEOUT")
	ErrUploadFileReadFailed = errors.New("UPLOAD_FILE_READ_FAILED")
	ErrR2UploadFailed       = errors.New("R2_UPLOAD_FAILED")

	errLocalUploadTimeout = errors.New("local_upload_timeout")
	uuidPattern           = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

var _ ThumbnailStorage = (*R2Storage)(nil)

type activeUpload struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type R2Storage struct {
	cfg       config.WorkerConfig
	client    *s3.Client
	transport *http.Transport

	mu       sync.Mutex
	stopping bool
	nextID   uint64
	active   map[uint64]activeUpload
}

func NewR2Storage(cfg config.WorkerConfig) *R2Storage {
	storage := &R2Storage{
		cfg:    cfg,
		active: make(map[uint64]activeUpload),
	}
	if cfg.Storage.IsConfigured() {
		var transport *http.Transport
		if base, ok := http.DefaultTransport.(*http.Transport); ok {
			transport = base.Clone()
		} else {
			transport = &http.Transport{}
		}
		storage.transport = transport
		endpoint := cfg.Storage.Endpoint
		storage.client = s3.New(s3.Options{
			Region:                     cfg.Storage.Region,
			BaseEndpoint:               &endpoint,
			Credentials:                credentials.NewStaticCredentialsProvider(cfg.Storage.AccessKeyID, cfg.Storage.SecretAccessKey, ""),
			UsePathStyle:               true,
			RetryMaxAttempts:           1,
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
			ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
			HTTPClient:                 &http.Client{Transport: transport},
		})
	}
	return storage
}

func (s *R2Storage) Upload(ctx context.Context, req UploadThumbnailRequest) (StoredThumbnail, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.client == nil || !s.cfg.Storage.IsConfigured() {
		return StoredThumbnail{}, ErrR2NotConfigured
	}

	s.mu.Lock()
	stopping := s.stopping
	s.mu.Unlock()
	if stopping || ctx.Err() != nil {
		return StoredThumbnail{}, ErrUploadAborted
	}

	if !uuidPattern.MatchString(req.SessionID) ||
		!uuidPattern.MatchString(req.JobID) ||
		req.Width < 1 ||
		req.Height < 1 ||
		req.SizeBytes < 3 ||
		req.SizeBytes > s.cfg.Job.MaxJPEGBytes {
		return StoredThumbnail{}, ErrInvalidUploadInput
	}

	timeout := time.Duration(s.cfg.Timeouts.UploadMs) * time.Millisecond
	if req.Timeout < 0 {
		return StoredThumbnail{}, ErrUploadTimeout
	}
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	if timeout <= 0 {
		return StoredThumbnail{}, ErrUploadTimeout
	}

	abortCtx, abortCancel := context.WithCancel(ctx)
	done := make(chan struct{})

	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		abortCancel()
		return StoredThumbnail{}, ErrUploadAborted
	}
	s.nextID++
	id := s.nextID
	s.active[id] = activeUpload{cancel: abortCancel, done: done}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.active, id)
		s.mu.Unlock()
		abortCancel()
		close(done)
	}()

	reqCtx, reqCancel := context.WithTimeoutCause(abortCtx, timeout, errLocalUploadTimeout)
	defer reqCancel()

	checkAbort := func() error {
		if reqCtx.Err() == nil {
			return nil
		}
		if errors.Is(context.Cause(reqCtx), errLocalUploadTimeout) {
			return ErrUploadTimeout
		}
		return ErrUploadAborted
	}

	if err := checkAbort(); err != nil {
		return StoredThumbnail{}, err
	}

	fd, err := syscall.Open(req.FilePath, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return StoredThumbnail{}, ErrUploadFileReadFailed
	}
	file := os.NewFile(uintptr(fd), req.FilePath)
	closed := false
	closeFile := func() {
		if !closed {
			closed = true
			_ = file.Close()
		}
	}
	defer closeFile()

	stat, err := file.Stat()
	if err != nil {
		return StoredThumbnail{}, ErrUploadFileReadFailed
	}
	if !stat.Mode().IsRegular() || stat.Size() != req.SizeBytes || stat.Size() > s.cfg.Job.MaxJPEGBytes {
		return StoredThumbnail{}, ErrInvalidUploadInput
	}

	buf := make([]byte, req.SizeBytes+1)
	var offset int64
	for offset < int64(len(buf)) {
		if err := checkAbort(); err != nil {
			return StoredThumbnail{}, err
		}
		n, readErr := file.Read(buf[offset:])
		offset += int64(n)
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return StoredThumbnail{}, ErrUploadFileReadFailed
		}
		if n == 0 {
			break
		}
	}
	if err := checkAbort(); err != nil {
		return StoredThumbnail{}, err
	}
	if offset != req.SizeBytes || buf[0] != 0xff || buf[1] != 0xd8 || buf[2] != 0xff {
		return StoredThumbnail{}, ErrInvalidUploadInput
	}
	closeFile()

	if err := checkAbort(); err != nil {
		return StoredThumbnail{}, err
	}

	objectKey := fmt.Sprintf("livestream-thumbnails/%s/%s.jpg", req.SessionID, req.JobID)
	bucket := s.cfg.Storage.Bucket
	contentType := contract.ContentTypeJPEG
	contentLength := offset

	_, err = s.client.PutObject(reqCtx, &s3.PutObjectInput{
		Bucket:        &bucket,
		Key:           &objectKey,
		Body:          bytes.NewReader(buf[:offset]),
		ContentType:   &contentType,
		ContentLength: &contentLength,
	})
	if err != nil {
		if abortErr := checkAbort(); abortErr != nil {
			return StoredThumbnail{}, abortErr
		}
		return StoredThumbnail{}, ErrR2UploadFailed
	}
	if err := checkAbort(); err != nil {
		return StoredThumbnail{}, err
	}

	return StoredThumbnail{
		ObjectKey:   objectKey,
		ContentType: contract.ContentTypeJPEG,
		SizeBytes:   offset,
		Width:       req.Width,
		Height:      req.Height,
	}, nil
}

func (s *R2Storage) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	s.stopping = true
	uploads := make([]activeUpload, 0, len(s.active))
	for _, u := range s.active {
		uploads = append(uploads, u)
	}
	s.mu.Unlock()

	for _, u := range uploads {
		u.cancel()
	}

	for _, u := range uploads {
		select {
		case <-u.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if s.transport != nil {
		s.transport.CloseIdleConnections()
	}
	return nil
}
