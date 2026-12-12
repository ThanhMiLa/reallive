package queue

import (
	"context"

	"reallive/media-worker/internal/contract"
)

var _ ThumbnailQueue = (*UnavailableQueue)(nil)

// UnavailableQueue is a stub ThumbnailQueue used when no Redis queue backend is wired.
type UnavailableQueue struct{}

func NewUnavailableQueue() *UnavailableQueue {
	return &UnavailableQueue{}
}

func (q *UnavailableQueue) Start() error {
	return nil
}

func (q *UnavailableQueue) IsReady(context.Context) bool {
	return false
}

func (q *UnavailableQueue) IsStopping() bool {
	return false
}

func (q *UnavailableQueue) EnqueueBatch(
	context.Context,
	[]contract.ThumbnailJobInput,
) (contract.ThumbnailBatchAcceptedResponse, error) {
	return contract.ThumbnailBatchAcceptedResponse{}, ErrQueueUnavailable
}

func (q *UnavailableQueue) Shutdown(context.Context) error {
	return nil
}
