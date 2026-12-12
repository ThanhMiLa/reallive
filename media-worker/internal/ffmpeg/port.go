package ffmpeg

import (
	"context"
	"reallive/media-worker/internal/contract"
	"time"
)

type ExtractThumbnailRequest struct {
	PlaybackURL string
	ReadToken   string
	OutputPath  string
	Width       int
	Height      int
	Timeout     time.Duration
}

type ExtractedThumbnail struct {
	FilePath    string `json:"filePath"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	SizeBytes   int64  `json:"sizeBytes"`
	ContentType string `json:"contentType"`
}

type CapturedThumbnail struct {
	ExtractedThumbnail
	Directory string `json:"directory"`
}

type FfmpegRunner interface {
	ExtractThumbnail(ctx context.Context, req ExtractThumbnailRequest) (ExtractedThumbnail, error)
	Shutdown(ctx context.Context) error
}

type CaptureService interface {
	Capture(ctx context.Context, job contract.ThumbnailJobInput) (CapturedThumbnail, error)
	Release(image CapturedThumbnail) error
}
