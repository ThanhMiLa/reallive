package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHealthcheckSubcommand(t *testing.T) {
	var readyStatus = http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/health/live":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"up"}`))
		case "/internal/health/ready":
			w.WriteHeader(readyStatus)
			_, _ = w.Write([]byte(`{"status":"up"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	t.Setenv("PORT", portStr)

	assert.Equal(t, 0, run([]string{"healthcheck"}, &bytes.Buffer{}, &bytes.Buffer{}))
	assert.Equal(t, 0, run([]string{"healthcheck", "--ready"}, &bytes.Buffer{}, &bytes.Buffer{}))

	readyStatus = http.StatusServiceUnavailable
	assert.Equal(t, 1, run([]string{"healthcheck", "--ready"}, &bytes.Buffer{}, &bytes.Buffer{}))

	t.Setenv("PORT", "invalid")
	assert.Equal(t, 1, run([]string{"healthcheck"}, &bytes.Buffer{}, &bytes.Buffer{}))
}

func TestUnknownSubcommandReturnsNonZero(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"unknown"}, &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "unknown command")
}

func TestDBIndexesRequiresMongoURI(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("MONGODB_URI", "")
	var stdout, stderr bytes.Buffer
	code := run([]string{"db-indexes"}, &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "MONGODB_URI is required")
}
