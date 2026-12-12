package storage

import (
	"context"
	"time"
)

type UploadThumbnailRequest struct {
	SessionID string
	JobID     string
	FilePath  string
	Width     int
	Height    int
	SizeBytes int64
	Timeout   time.Duration
}

type StoredThumbnail struct {
	ObjectKey   string `json:"objectKey"`
	ContentType string `json:"contentType"`
	SizeBytes   int64  `json:"sizeBytes"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
}

type ThumbnailStorage interface {
	Upload(ctx context.Context, req UploadThumbnailRequest) (StoredThumbnail, error)
	Shutdown(ctx context.Context) error
}
