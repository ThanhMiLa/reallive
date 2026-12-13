package roomqueue

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueueSerializesRoomRecoversAndIsolatesRooms(t *testing.T) {
	q := New()
	var mu sync.Mutex
	var order []string

	record := func(item string) {
		mu.Lock()
		order = append(order, item)
		mu.Unlock()
	}

	startedFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstErrCh := make(chan error, 1)
	secondDone := make(chan error, 1)

	go func() {
		firstErrCh <- q.Run("room-a", func() error {
			close(startedFirst)
			<-releaseFirst
			record("first")
			return errors.New("test")
		})
	}()

	<-startedFirst

	go func() {
		secondDone <- q.Run("room-a", func() error {
			record("second")
			return nil
		})
	}()

	err := q.Run("room-b", func() error {
		record("other")
		return nil
	})
	require.NoError(t, err)

	mu.Lock()
	assert.Equal(t, []string{"other"}, order)
	mu.Unlock()

	close(releaseFirst)
	require.EqualError(t, <-firstErrCh, "test")
	require.NoError(t, <-secondDone)

	assert.Equal(t, []string{"other", "first", "second"}, order)
	assert.Equal(t, 0, q.ActiveRooms())
}

func TestQueueRecoversSubsequentTaskAfterPanic(t *testing.T) {
	q := New()
	panicStarted := make(chan struct{})
	releasePanic := make(chan struct{})
	panicDone := make(chan struct{})
	nextDone := make(chan error, 1)

	go func() {
		defer func() {
			_ = recover()
			close(panicDone)
		}()
		_ = q.Run("room-p", func() error {
			close(panicStarted)
			<-releasePanic
			panic("boom")
		})
	}()

	<-panicStarted

	go func() {
		nextDone <- q.Run("room-p", func() error {
			return nil
		})
	}()

	close(releasePanic)
	<-panicDone
	require.NoError(t, <-nextDone)
	assert.Equal(t, 0, q.ActiveRooms())
}
