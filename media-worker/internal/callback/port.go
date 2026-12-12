package callback

import (
	"context"
	"reallive/media-worker/internal/contract"
	"time"
)

type SendOptions struct {
	Timeout time.Duration
}

type ThumbnailCallbackClient interface {
	Send(ctx context.Context, result contract.ThumbnailResult, opts SendOptions) (contract.ThumbnailCallbackResponse, error)
	Shutdown(ctx context.Context) error
}
