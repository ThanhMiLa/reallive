package healthcheck

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckSucceedsWhenReadyFileAndListenersExist(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "ready")
	require.NoError(t, os.WriteFile(readyFile, []byte{}, 0o644))

	listeners := make([]net.Listener, 0, 3)
	addrs := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		listeners = append(listeners, ln)
		addrs = append(addrs, ln.Addr().String())
	}
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()

	err := Check(readyFile, addrs, time.Second)
	assert.NoError(t, err)
}

func TestCheckFailsWhenReadyFileMissing(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "does-not-exist")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	err = Check(readyFile, []string{ln.Addr().String()}, 500*time.Millisecond)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "readiness file missing")
}

func TestCheckFailsWhenReadyPathIsDirectory(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	err = Check(dir, []string{ln.Addr().String()}, 500*time.Millisecond)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")
}

func TestCheckFailsWhenListenerClosed(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "ready")
	require.NoError(t, os.WriteFile(readyFile, []byte{}, 0o644))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := ln.Addr().String()
	require.NoError(t, ln.Close())

	err = Check(readyFile, []string{closedAddr}, 500*time.Millisecond)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unavailable")
}
