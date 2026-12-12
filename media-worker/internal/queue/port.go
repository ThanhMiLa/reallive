package queue

import (
	"context"
	"errors"
	"reallive/media-worker/internal/contract"
)

var ErrQueueUnavailable = errors.New("Thumbnail queue is not available")

type ThumbnailQueue interface {
	Start() error
	IsReady(ctx context.Context) bool
	IsStopping() bool
	EnqueueBatch(ctx context.Context, jobs []contract.ThumbnailJobInput) (contract.ThumbnailBatchAcceptedResponse, error)
	Shutdown(ctx context.Context) error
}
