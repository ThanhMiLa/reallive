package roomqueue

import "sync"

// Queue executes actions strictly FIFO per room ID without blocking other rooms.
// Idle room entries are automatically removed to prevent unbounded memory growth.
type Queue struct {
	mu    sync.Mutex
	tails map[string]chan struct{}
}

// New creates an empty Queue.
func New() *Queue {
	return &Queue{
		tails: make(map[string]chan struct{}),
	}
}

// Run executes fn after all previously queued actions for roomID have finished.
// Errors or panics inside fn do not stall subsequent actions for roomID.
func (q *Queue) Run(roomID string, fn func() error) error {
	next := make(chan struct{})

	q.mu.Lock()
	prev := q.tails[roomID]
	q.tails[roomID] = next
	q.mu.Unlock()

	if prev != nil {
		<-prev
	}

	defer func() {
		q.mu.Lock()
		if q.tails[roomID] == next {
			delete(q.tails, roomID)
		}
		q.mu.Unlock()
		close(next)
	}()

	return fn()
}

// Do runs a typed action serialized within roomID.
func Do[T any](q *Queue, roomID string, fn func() (T, error)) (T, error) {
	var result T
	err := q.Run(roomID, func() error {
		var callErr error
		result, callErr = fn()
		return callErr
	})
	return result, err
}

// ActiveRooms reports the number of rooms currently tracked (for diagnostics/tests).
func (q *Queue) ActiveRooms() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.tails)
}
