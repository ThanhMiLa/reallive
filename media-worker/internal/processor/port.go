package processor

import (
	"context"
	"reallive/media-worker/internal/contract"
)

type ThumbnailProcessor interface {
	Process(ctx context.Context, job contract.ThumbnailJobInput) error
}
