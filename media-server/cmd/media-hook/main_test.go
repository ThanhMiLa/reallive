package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func envLookup(m map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := m[key]
		return v, ok
	}
}

func TestRunCommandValidation(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run(nil, envLookup(nil), strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "Media hook failed; reason=invalid-command")

	stderr.Reset()
	code = run([]string{"unknown"}, envLookup(nil), strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "Media hook failed; reason=invalid-command")

	stderr.Reset()
	code = run([]string{"hook"}, envLookup(nil), strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "Media hook failed; reason=invalid-action")

	stderr.Reset()
	code = run([]string{"healthcheck", "--extra"}, envLookup(nil), strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "Media healthcheck failed; reason=invalid-args")
}

func TestRunHookFixtureNoop(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"hook", "online"},
		envLookup(map[string]string{"STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS": ""}),
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	assert.Equal(t, 0, code)
	assert.Empty(t, stderr.String())
}
