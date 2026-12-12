package callback

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

type capturedCallbackRequest struct {
	method      string
	path        string
	token       string
	contentType string
	body        []byte
}

type mockCallbackServer struct {
	server           *httptest.Server
	mu               sync.Mutex
	mode             string
	statusOverride   int
	requests         []capturedCallbackRequest
	redirectRequests atomic.Int32
	closedResponses  atomic.Int32
	requestSeen      chan struct{}
	unblock          chan struct{}
}

func newMockCallbackServer(t *testing.T) *mockCallbackServer {
	t.Helper()
	m := &mockCallbackServer{
		mode:        "applied",
		requestSeen: make(chan struct{}, 16),
		unblock:     make(chan struct{}),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/second" {
			m.redirectRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"outcome":"APPLIED"}`))
			return
		}

		m.mu.Lock()
		m.requests = append(m.requests, capturedCallbackRequest{
			method:      r.Method,
			path:        r.URL.Path,
			token:       r.Header.Get("X-Internal-Token"),
			contentType: r.Header.Get("Content-Type"),
			body:        body,
		})
		mode := m.mode
		statusOverride := m.statusOverride
		m.mu.Unlock()

		select {
		case m.requestSeen <- struct{}{}:
		default:
		}

		if statusOverride != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(statusOverride)
			_, _ = w.Write([]byte(`{"error":"test"}`))
			return
		}

		switch mode {
		case "error-body-hang", "wrong-content-type-hang", "partial-json-hang":
			contentType := "application/json"
			status := http.StatusOK
			if mode == "error-body-hang" {
				status = http.StatusServiceUnavailable
			}
			if mode == "wrong-content-type-hang" {
				contentType = "text/plain"
			}
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = w.Write([]byte("{"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				m.closedResponses.Add(1)
			case <-m.unblock:
			}
		case "hang":
			select {
			case <-r.Context().Done():
			case <-m.unblock:
			}
		case "bad-status":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"unavailable"}`))
		case "invalid-json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("not-json"))
		case "invalid-outcome":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"outcome":"MAYBE"}`))
		case "wrong-content-type":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"outcome":"APPLIED"}`))
		case "oversized":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			padding := strings.Repeat("a", maxResponseBytes+64)
			_, _ = w.Write([]byte(`{"outcome":"APPLIED","pad":"` + padding + `"}`))
		case "redirect":
			w.Header().Set("Location", m.server.URL+"/second")
			w.WriteHeader(http.StatusFound)
		case "ignored":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"outcome":"IGNORED"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"outcome":"APPLIED"}`))
		}
	}))
	t.Cleanup(func() {
		close(m.unblock)
		m.server.Close()
	})
	return m
}

func (m *mockCallbackServer) setMode(mode string) {
	m.mu.Lock()
	m.mode = mode
	m.mu.Unlock()
}

func (m *mockCallbackServer) setStatusOverride(status int) {
	m.mu.Lock()
	m.statusOverride = status
	m.mu.Unlock()
}

func (m *mockCallbackServer) getRequests() []capturedCallbackRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]capturedCallbackRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

func sampleResult() contract.ThumbnailResult {
	sessionID := uuid.NewString()
	jobID := uuid.NewString()
	return contract.ThumbnailResult{
		JobID:       jobID,
		SessionID:   sessionID,
		ObjectKey:   "livestream-thumbnails/" + sessionID + "/" + jobID + ".jpg",
		ContentType: contract.ContentTypeJPEG,
		SizeBytes:   48210,
		Width:       640,
		Height:      360,
	}
}

func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	cfg, err := config.LoadWorkerConfig(map[string]string{
		"STREAM_SERVICE_BASE_URL": baseURL,
	})
	require.NoError(t, err)
	c := NewClient(cfg)
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return c
}

func TestCallbackClient_PostsExactContractAndAcceptsApplied(t *testing.T) {
	mock := newMockCallbackServer(t)
	client := newTestClient(t, mock.server.URL)

	payload := sampleResult()
	resp, err := client.Send(context.Background(), payload, SendOptions{})
	require.NoError(t, err)
	assert.Equal(t, contract.ThumbnailCallbackResponse{Outcome: contract.OutcomeApplied}, resp)

	reqs := mock.getRequests()
	require.Len(t, reqs, 1)
	assert.Equal(t, http.MethodPost, reqs[0].method)
	assert.Equal(t, callbackPath, reqs[0].path)
	assert.Empty(t, reqs[0].token)
	assert.Contains(t, reqs[0].contentType, "application/json")

	var decoded contract.ThumbnailResult
	require.NoError(t, json.Unmarshal(reqs[0].body, &decoded))
	assert.Equal(t, payload, decoded)
}

func TestCallbackClient_AcceptsIgnored(t *testing.T) {
	mock := newMockCallbackServer(t)
	mock.setMode("ignored")
	client := newTestClient(t, mock.server.URL)

	resp, err := client.Send(context.Background(), sampleResult(), SendOptions{})
	require.NoError(t, err)
	assert.Equal(t, contract.ThumbnailCallbackResponse{Outcome: contract.OutcomeIgnored}, resp)
	assert.Len(t, mock.getRequests(), 1)
}

func TestCallbackClient_RejectsNon200StatusesWithoutRetrying(t *testing.T) {
	for _, status := range []int{400, 401, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			mock := newMockCallbackServer(t)
			mock.setStatusOverride(status)
			client := newTestClient(t, mock.server.URL)

			_, err := client.Send(context.Background(), sampleResult(), SendOptions{})
			require.ErrorIs(t, err, ErrCallbackRejected)
			assert.Len(t, mock.getRequests(), 1)
		})
	}
}

func TestCallbackClient_NormalizesConnectionFailuresWithoutRetrying(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	client := newTestClient(t, "http://"+addr)
	_, err = client.Send(context.Background(), sampleResult(), SendOptions{})
	require.ErrorIs(t, err, ErrCallbackFailed)
}

func TestCallbackClient_TimeoutHang(t *testing.T) {
	mock := newMockCallbackServer(t)
	mock.setMode("hang")
	client := newTestClient(t, mock.server.URL)

	_, err := client.Send(context.Background(), sampleResult(), SendOptions{Timeout: 200 * time.Millisecond})
	require.ErrorIs(t, err, ErrCallbackTimeout)
	assert.Len(t, mock.getRequests(), 1)
}

func TestCallbackClient_DoesNotFollowRedirects(t *testing.T) {
	mock := newMockCallbackServer(t)
	mock.setMode("redirect")
	client := newTestClient(t, mock.server.URL)

	_, err := client.Send(context.Background(), sampleResult(), SendOptions{})
	require.ErrorIs(t, err, ErrCallbackFailed)
	assert.Len(t, mock.getRequests(), 1)
	assert.Equal(t, int32(0), mock.redirectRequests.Load())
}

func TestCallbackClient_RejectsMalformedAndOversizedResponses(t *testing.T) {
	cases := []struct {
		mode string
		want error
	}{
		{mode: "bad-status", want: ErrCallbackRejected},
		{mode: "invalid-json", want: ErrCallbackInvalidResponse},
		{mode: "invalid-outcome", want: ErrCallbackInvalidResponse},
		{mode: "wrong-content-type", want: ErrCallbackInvalidResponse},
		{mode: "oversized", want: ErrCallbackInvalidResponse},
	}

	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			mock := newMockCallbackServer(t)
			mock.setMode(tc.mode)
			client := newTestClient(t, mock.server.URL)

			_, err := client.Send(context.Background(), sampleResult(), SendOptions{})
			require.ErrorIs(t, err, tc.want)
			assert.Len(t, mock.getRequests(), 1)
		})
	}
}

func TestCallbackClient_ClosesHangingUnfinishedResponsesImmediately(t *testing.T) {
	cases := []struct {
		mode    string
		wantErr error
	}{
		{mode: "error-body-hang", wantErr: ErrCallbackRejected},
		{mode: "wrong-content-type-hang", wantErr: ErrCallbackInvalidResponse},
		{mode: "partial-json-hang", wantErr: ErrCallbackTimeout},
	}

	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			mock := newMockCallbackServer(t)
			mock.setMode(tc.mode)
			client := newTestClient(t, mock.server.URL)

			started := time.Now()
			_, err := client.Send(context.Background(), sampleResult(), SendOptions{Timeout: 200 * time.Millisecond})
			elapsed := time.Since(started)
			require.ErrorIs(t, err, tc.wantErr)

			if tc.mode != "partial-json-hang" {
				// Must fail promptly without waiting for the timeout.
				assert.Less(t, elapsed, 150*time.Millisecond)
			}

			deadline := time.Now().Add(time.Second)
			for mock.closedResponses.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			assert.Greater(t, mock.closedResponses.Load(), int32(0), "expected server to observe closed response body")
			assert.Len(t, mock.getRequests(), 1)
		})
	}
}

func TestCallbackClient_CallerCancellationAndShutdownAbort(t *testing.T) {
	mock := newMockCallbackServer(t)
	mock.setMode("hang")
	client := newTestClient(t, mock.server.URL)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := client.Send(ctx, sampleResult(), SendOptions{})
		errCh <- err
	}()

	select {
	case <-mock.requestSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not reach server")
	}
	cancel()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, ErrCallbackAborted)
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not abort on caller cancel")
	}
	assert.Len(t, mock.getRequests(), 1)

	// Shutdown abort
	errCh2 := make(chan error, 1)
	go func() {
		_, err := client.Send(context.Background(), sampleResult(), SendOptions{})
		errCh2 <- err
	}()

	select {
	case <-mock.requestSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("second callback did not reach server")
	}

	require.NoError(t, client.Shutdown(context.Background()))

	select {
	case err := <-errCh2:
		require.ErrorIs(t, err, ErrCallbackAborted)
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not abort on Shutdown")
	}
	assert.Len(t, mock.getRequests(), 2)

	// Rejects new sends after Shutdown
	_, err := client.Send(context.Background(), sampleResult(), SendOptions{})
	require.ErrorIs(t, err, ErrCallbackAborted)
}

func TestCallbackClient_RejectsInvalidResultAndNegativeTimeoutBeforeSending(t *testing.T) {
	mock := newMockCallbackServer(t)
	client := newTestClient(t, mock.server.URL)

	base := sampleResult()
	invalidCases := []contract.ThumbnailResult{
		func() contract.ThumbnailResult { r := base; r.ObjectKey = "other/key.jpg"; return r }(),
		func() contract.ThumbnailResult { r := base; r.JobID = "not-a-uuid"; return r }(),
		func() contract.ThumbnailResult { r := base; r.SessionID = "not-a-uuid"; return r }(),
		func() contract.ThumbnailResult { r := base; r.ContentType = "image/png"; return r }(),
		func() contract.ThumbnailResult { r := base; r.SizeBytes = 2; return r }(),
		func() contract.ThumbnailResult { r := base; r.SizeBytes = 6_000_000; return r }(),
		func() contract.ThumbnailResult { r := base; r.Width = 0; return r }(),
		func() contract.ThumbnailResult { r := base; r.Height = 0; return r }(),
	}
	for _, invalid := range invalidCases {
		_, err := client.Send(context.Background(), invalid, SendOptions{})
		require.ErrorIs(t, err, ErrInvalidCallbackResult)
	}

	_, err := client.Send(context.Background(), base, SendOptions{Timeout: -time.Second})
	require.ErrorIs(t, err, ErrCallbackTimeout)

	assert.Empty(t, mock.getRequests())
}
