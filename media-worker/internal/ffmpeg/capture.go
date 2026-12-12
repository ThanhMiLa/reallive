package ffmpeg

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

var (
	uuidPattern        = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	tempDirBasePattern = regexp.MustCompile(`^thumbnail-[0-9a-fA-F-]+-[a-zA-Z0-9_-]+$`)
)

var _ CaptureService = (*DefaultCaptureService)(nil)

type DefaultCaptureService struct {
	cfg    config.WorkerConfig
	runner FfmpegRunner
}

func NewCaptureService(cfg config.WorkerConfig, runner FfmpegRunner) *DefaultCaptureService {
	return &DefaultCaptureService{
		cfg:    cfg,
		runner: runner,
	}
}

func (s *DefaultCaptureService) Capture(ctx context.Context, job contract.ThumbnailJobInput) (CapturedThumbnail, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	if !uuidPattern.MatchString(job.JobID) ||
		!uuidPattern.MatchString(job.SessionID) ||
		!isAllowedPlaybackURL(job.PlaybackURL, job.SessionID, s.cfg.HTTP.HLSEdgeBaseURL) {
		return CapturedThumbnail{}, ErrInvalidJob
	}

	now := time.Now()
	expiry, errExpiry := time.Parse(time.RFC3339Nano, job.ReadExpiresAt)
	deadline, errDeadline := time.Parse(time.RFC3339Nano, job.JobDeadlineAt)
	if errExpiry != nil || errDeadline != nil || !expiry.After(now) || !deadline.After(now) {
		return CapturedThumbnail{}, ErrJobExpired
	}

	root, err := filepath.Abs(s.cfg.Job.TempDir)
	if err != nil {
		return CapturedThumbnail{}, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return CapturedThumbnail{}, err
	}

	directory, err := os.MkdirTemp(root, "thumbnail-"+job.JobID+"-")
	if err != nil {
		return CapturedThumbnail{}, err
	}

	cleanup := func() {
		if rmErr := os.RemoveAll(directory); rmErr != nil {
			slog.Warn("Temporary cleanup failed", "jobId", job.JobID)
		}
	}

	timeout := time.Duration(s.cfg.Timeouts.FFmpegMs) * time.Millisecond
	if rem := time.Until(deadline); rem < timeout {
		timeout = rem
	}

	image, err := s.runner.ExtractThumbnail(ctx, ExtractThumbnailRequest{
		PlaybackURL: job.PlaybackURL,
		ReadToken:   job.ReadToken,
		OutputPath:  filepath.Join(directory, "thumbnail.jpg"),
		Width:       s.cfg.Job.Width,
		Height:      s.cfg.Job.Height,
		Timeout:     timeout,
	})
	if err != nil {
		cleanup()
		return CapturedThumbnail{}, err
	}
	if ctx.Err() != nil {
		cleanup()
		return CapturedThumbnail{}, ErrCaptureAborted
	}

	return CapturedThumbnail{
		ExtractedThumbnail: image,
		Directory:          directory,
	}, nil
}

func (s *DefaultCaptureService) Release(image CapturedThumbnail) error {
	if image.Directory == "" || image.FilePath == "" {
		return ErrInvalidTempDirectory
	}
	dir, err := filepath.Abs(image.Directory)
	if err != nil {
		return ErrInvalidTempDirectory
	}
	root, err := filepath.Abs(s.cfg.Job.TempDir)
	if err != nil {
		return ErrInvalidTempDirectory
	}
	filePath, err := filepath.Abs(image.FilePath)
	if err != nil {
		return ErrInvalidTempDirectory
	}
	if filepath.Dir(dir) != root ||
		!tempDirBasePattern.MatchString(filepath.Base(dir)) ||
		filePath != filepath.Join(dir, "thumbnail.jpg") {
		return ErrInvalidTempDirectory
	}
	return os.RemoveAll(dir)
}

func isAllowedPlaybackURL(playbackURL string, sessionID string, configuredBaseURL string) bool {
	if playbackURL == "" || configuredBaseURL == "" {
		return false
	}
	if strings.ContainsAny(playbackURL, " \t\r\n") || strings.ContainsAny(configuredBaseURL, " \t\r\n") {
		return false
	}

	source, err := url.Parse(playbackURL)
	if err != nil {
		return false
	}
	base, err := url.Parse(configuredBaseURL)
	if err != nil {
		return false
	}

	baseOrigin, ok := canonicalOrigin(base)
	if !ok || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || strings.Contains(configuredBaseURL, "#") {
		return false
	}
	if base.Path != "" && base.Path != "/" {
		return false
	}

	sourceOrigin, ok := canonicalOrigin(source)
	if !ok || source.User != nil || source.RawQuery != "" || source.ForceQuery || source.Fragment != "" || strings.Contains(playbackURL, "#") {
		return false
	}
	if sourceOrigin != baseOrigin {
		return false
	}

	expectedPath := "/live/" + sessionID + "/index.m3u8"
	return source.Path == expectedPath && source.EscapedPath() == expectedPath
}

func canonicalOrigin(u *url.URL) (string, bool) {
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return "", false
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	host := hostname
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host, true
}
