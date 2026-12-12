package entrypoint

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envMap(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func TestWaitsForControlAPIThenCallsBackendOnce(t *testing.T) {
	var controlReady atomic.Bool
	var infoCalls atomic.Int32
	var postCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v3/info":
			infoCalls.Add(1)
			if !controlReady.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"started":"boot-1"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"started":"boot-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/restore":
			postCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":1000,"result":{"restoredChannels":2}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	readyFile := filepath.Join(t.TempDir(), "ready")
	env := map[string]string{
		"MEDIA_CONTROL_BASE_URL":            server.URL,
		"STREAM_MEDIA_STARTUP_CALLBACK_URL": server.URL + "/restore",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		RestoreIngestPaths(ctx, envMap(env), readyFile, NewHTTPClient(time.Second), time.Second, 15*time.Millisecond, &stdout, &stderr)
	}()

	require.Eventually(t, func() bool { return infoCalls.Load() >= 2 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(0), postCalls.Load())
	assert.False(t, fileExists(readyFile))

	controlReady.Store(true)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("recovery goroutine did not finish")
	}

	assert.Equal(t, int32(1), postCalls.Load())
	assert.True(t, fileExists(readyFile))
	assert.Contains(t, stdout.String(), "Media startup complete; ingest recovery acknowledged")
}

func TestTwoPhaseRecoveryDoesNotRepeatInfoProbesDuringCallbackRetriesMS02(t *testing.T) {
	var infoCalls atomic.Int32
	var postCalls atomic.Int32
	var callbackStatus atomic.Int32
	callbackStatus.Store(http.StatusServiceUnavailable)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v3/info":
			infoCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"started":"2026-12-12T12:00:00Z"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/restore":
			postCalls.Add(1)
			status := int(callbackStatus.Load())
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"code":1000,"result":{"restoredChannels":0}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	readyFile := filepath.Join(t.TempDir(), "ready")
	env := map[string]string{
		"MEDIA_CONTROL_BASE_URL":            server.URL,
		"STREAM_MEDIA_STARTUP_CALLBACK_URL": server.URL + "/restore",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		RestoreIngestPaths(ctx, envMap(env), readyFile, NewHTTPClient(time.Second), time.Second, 15*time.Millisecond, &stdout, &stderr)
	}()

	require.Eventually(t, func() bool { return postCalls.Load() >= 3 }, 2*time.Second, 10*time.Millisecond)
	assert.False(t, fileExists(readyFile))
	// MS02 guarantee: /v3/info was only probed once even across multiple POST failures.
	assert.Equal(t, int32(1), infoCalls.Load())

	callbackStatus.Store(http.StatusOK)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("recovery goroutine did not finish after backend came up")
	}

	assert.Equal(t, int32(1), infoCalls.Load())
	assert.True(t, fileExists(readyFile))
}

func TestRestoreCallbackRejectsInvalidResponseContracts(t *testing.T) {
	badPayloads := []string{
		`{"code":1001,"result":{"restoredChannels":1}}`,
		`{"code":1000,"result":{}}`,
		`{"code":1000,"result":{"restoredChannels":null}}`,
		`{"code":1000,"result":{"restoredChannels":1.5}}`,
		`{"code":1000,"result":{"restoredChannels":true}}`,
		`{"code":1000,"result":{"restoredChannels":"1"}}`,
		`not-json`,
	}

	for _, body := range badPayloads {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
		}))
		err := invokeRestoreCallback(context.Background(), NewHTTPClient(time.Second), server.URL, time.Second)
		server.Close()
		assert.Error(t, err, "expected failure for payload: %s", body)
	}
}

func TestRestoreRejectsRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer server.Close()

	err := invokeRestoreCallback(context.Background(), NewHTTPClient(time.Second), server.URL, time.Second)
	var statusErr *httpStatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusFound, statusErr.Status)
}

func TestShutdownCancelsStartupRetries(t *testing.T) {
	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v3/info" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"started":"boot-1"}`))
			return
		}
		postCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":5000}`))
	}))
	defer server.Close()

	readyFile := filepath.Join(t.TempDir(), "ready")
	env := map[string]string{
		"MEDIA_CONTROL_BASE_URL":            server.URL,
		"STREAM_MEDIA_STARTUP_CALLBACK_URL": server.URL + "/restore",
	}

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		RestoreIngestPaths(ctx, envMap(env), readyFile, NewHTTPClient(time.Second), time.Second, 20*time.Millisecond, &stdout, &stderr)
	}()

	require.Eventually(t, func() bool { return postCalls.Load() >= 1 }, 2*time.Second, 10*time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("recovery goroutine did not stop on cancel")
	}
	assert.False(t, fileExists(readyFile))
}

func TestFixtureExplicitlyDisablesRecovery(t *testing.T) {
	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v3/info" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"started":"boot-1"}`))
			return
		}
		postCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	readyFile := filepath.Join(t.TempDir(), "ready")
	env := map[string]string{
		"MEDIA_CONTROL_BASE_URL":            server.URL,
		"STREAM_MEDIA_STARTUP_CALLBACK_URL": "",
	}

	var stdout, stderr bytes.Buffer
	RestoreIngestPaths(context.Background(), envMap(env), readyFile, NewHTTPClient(time.Second), time.Second, 15*time.Millisecond, &stdout, &stderr)

	assert.Equal(t, int32(0), postCalls.Load())
	assert.True(t, fileExists(readyFile))
	assert.Contains(t, stdout.String(), "Media startup complete; ingest recovery disabled for fixture")
}

func TestInvalidURLLogsAndDoesNotMarkReady(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "ready")
	env := map[string]string{
		"MEDIA_CONTROL_BASE_URL": "ftp://127.0.0.1:9997",
	}

	var stdout, stderr bytes.Buffer
	RestoreIngestPaths(context.Background(), envMap(env), readyFile, NewHTTPClient(time.Second), time.Second, 15*time.Millisecond, &stdout, &stderr)

	assert.False(t, fileExists(readyFile))
	assert.Contains(t, stderr.String(), "Media startup failed; reason=invalid-url")
}

func TestSupervisorForwardsSigtermAsSigintAndCleansReadiness(t *testing.T) {
	var restored sync.Once
	restoredCh := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v3/info" {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"started": "boot-1"})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":1000,"result":{"restoredChannels":1}}`))
		restored.Do(func() { close(restoredCh) })
	}))
	defer server.Close()

	dir := t.TempDir()
	readyFile := filepath.Join(dir, "media-startup-ready")
	childReady := filepath.Join(dir, "child-ready")

	// Build a tiny shell script child that exits 0 strictly on SIGINT.
	childScript := filepath.Join(dir, "child.sh")
	scriptContent := "#!/bin/sh\n" +
		"trap 'exit 0' INT\n" +
		"touch '" + childReady + "'\n" +
		"while true; do sleep 1; done\n"
	require.NoError(t, os.WriteFile(childScript, []byte(scriptContent), 0o755))

	// Build the test binary runner via a dedicated supervisor subprocess? Even cleaner:
	// build cmd/media-hook? Here we test Run directly by compiling a tiny helper or invoking go test helper.
	supervisor := exec.Command(os.Args[0], "-test.run=^TestSupervisorHelperProcess$")
	supervisor.Env = append(os.Environ(),
		"MEDIA_ENTRYPOINT_RUN_SUPERVISOR=1",
		"MEDIA_ENTRYPOINT_READY_FILE="+readyFile,
		"MEDIA_ENTRYPOINT_CHILD_SCRIPT="+childScript,
		"MEDIA_CONTROL_BASE_URL="+server.URL,
		"STREAM_MEDIA_STARTUP_CALLBACK_URL="+server.URL+"/restore",
	)
	var outBuf, errBuf bytes.Buffer
	supervisor.Stdout = &outBuf
	supervisor.Stderr = &errBuf

	require.NoError(t, supervisor.Start())
	defer func() {
		if supervisor.Process != nil {
			_ = supervisor.Process.Kill()
		}
	}()

	select {
	case <-restoredCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("restore callback not called; stdout=%s stderr=%s", outBuf.String(), errBuf.String())
	}

	require.Eventually(t, func() bool { return fileExists(readyFile) }, 3*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return fileExists(childReady) }, 3*time.Second, 20*time.Millisecond)

	require.NoError(t, supervisor.Process.Signal(syscall.SIGTERM))

	err := supervisor.Wait()
	assert.NoError(t, err, "stdout=%s stderr=%s", outBuf.String(), errBuf.String())
	assert.False(t, fileExists(readyFile))
}

func TestSupervisorHelperProcess(t *testing.T) {
	if os.Getenv("MEDIA_ENTRYPOINT_RUN_SUPERVISOR") != "1" {
		return
	}
	code := Run(Options{
		ReadyFile:      os.Getenv("MEDIA_ENTRYPOINT_READY_FILE"),
		RequestTimeout: time.Second,
		RetryDelay:     20 * time.Millisecond,
		ChildCommand:   []string{"/bin/sh", os.Getenv("MEDIA_ENTRYPOINT_CHILD_SCRIPT")},
	})
	os.Exit(code)
}
