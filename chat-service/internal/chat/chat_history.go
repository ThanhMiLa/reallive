package chat

import (
	"context"
	"slices"
	"sync"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/cursor"
	"reallive/chat-service/internal/repo"
)

const historyPageSize int64 = 50

// HistoryRepository defines the persistence reads needed for cursor pagination.
type HistoryRepository interface {
	FindCounterBySessionID(ctx context.Context, streamID string) (*repo.Counter, error)
	FindMessages(ctx context.Context, streamID string, rng repo.HistoryRange, direction int, limit int64) ([]repo.StoredMessage, error)
	ExistsBefore(ctx context.Context, streamID string, sequence, through int64) (bool, error)
	ExistsAfter(ctx context.Context, streamID string, sequence, through int64) (bool, error)
}

// HistoryService validates cursors and computes pagination boundaries.
type HistoryService struct {
	repo HistoryRepository
}

// NewHistoryService creates a HistoryService backed by repo.
func NewHistoryService(r HistoryRepository) *HistoryService {
	return &HistoryService{repo: r}
}

// History retrieves a bounded page of at most 50 messages in ascending sequence order.
func (s *HistoryService) History(ctx context.Context, streamID string, query HistoryQuery) (HistoryPage, error) {
	if query.Before != nil && query.After != nil {
		return HistoryPage{}, apperror.Invalid("Use before or after, not both")
	}

	counter, err := s.repo.FindCounterBySessionID(ctx, streamID)
	if err != nil {
		return HistoryPage{}, err
	}
	head := int64(0)
	if counter != nil {
		head = counter.Value
	}

	rng, err := parseHistoryRange(streamID, query, head)
	if err != nil {
		return HistoryPage{}, err
	}

	direction := -1
	if rng.After != nil {
		direction = 1
	}

	rows, err := s.repo.FindMessages(ctx, streamID, rng, direction, historyPageSize)
	if err != nil {
		return HistoryPage{}, err
	}
	if direction == -1 {
		slices.Reverse(rows)
	}

	// Empty boundary pages must still permit navigating back into retained history.
	var first, last int64
	if len(rows) > 0 {
		first = rows[0].Sequence
		last = rows[len(rows)-1].Sequence
	} else {
		if rng.After == nil {
			if rng.Before != nil {
				first = *rng.Before
			} else {
				first = 0
			}
		} else {
			first = min(*rng.After, rng.Through) + 1
		}

		if rng.Before == nil {
			if rng.After != nil {
				last = min(*rng.After, rng.Through)
			} else {
				last = rng.Through
			}
		} else {
			last = max(int64(0), *rng.Before-1)
		}
	}

	var (
		hasOlder, hasNewer bool
		olderErr, newerErr error
		wg                 sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		hasOlder, olderErr = s.repo.ExistsBefore(ctx, streamID, first, rng.Through)
	}()
	go func() {
		defer wg.Done()
		hasNewer, newerErr = s.repo.ExistsAfter(ctx, streamID, last, rng.Through)
	}()
	wg.Wait()

	if olderErr != nil {
		return HistoryPage{}, olderErr
	}
	if newerErr != nil {
		return HistoryPage{}, newerErr
	}

	var olderSequence *int64
	if hasOlder || len(rows) > 0 {
		v := first
		olderSequence = &v
	}

	return ToHistoryPage(streamID, rows, HistoryPageBounds{
		OlderSequence: olderSequence,
		NewerSequence: last,
		Through:       rng.Through,
		HasOlder:      hasOlder,
		HasNewer:      hasNewer,
	}), nil
}

func parseHistoryRange(streamID string, query HistoryQuery, head int64) (repo.HistoryRange, error) {
	through := head
	if query.Through != nil {
		parsed, err := cursor.Decode(*query.Through, streamID)
		if err != nil {
			return repo.HistoryRange{}, err
		}
		through = parsed
	}
	if through > head {
		return repo.HistoryRange{}, apperror.Invalid("Cursor is ahead of this stream")
	}

	rng := repo.HistoryRange{Through: through}
	if query.Before != nil {
		parsed, err := cursor.Decode(*query.Before, streamID)
		if err != nil {
			return repo.HistoryRange{}, err
		}
		rng.Before = &parsed
	}
	if query.After != nil {
		parsed, err := cursor.Decode(*query.After, streamID)
		if err != nil {
			return repo.HistoryRange{}, err
		}
		rng.After = &parsed
	}
	return rng, nil
}
