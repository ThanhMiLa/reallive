package config

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mapLookup(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func TestValidateHTTPURL(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:9997",
		"http://host.docker.internal:8082/stream/internal/api/media/restore-ingest-paths",
		"https://media.example.com/callback",
		"https://media.example.com:8443/v1/restore",
	}
	for _, raw := range valid {
		got, err := ValidateHTTPURL(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, raw, got)
	}

	invalid := []string{
		"",
		"   ",
		"ftp://example.com/path",
		"http://user:pass@example.com/path",
		"http://example.com/path?token=secret",
		"http://example.com/path?",
		"http://example.com/path#frag",
		"http://example.com/path#",
		"http://example.com:0/path",
		"http://example.com:65536/path",
		"http://example.com:/path",
		" http://127.0.0.1:9997",
		"http:///path",
	}
	for _, raw := range invalid {
		_, err := ValidateHTTPURL(raw)
		var valErr *ValidationError
		require.ErrorAs(t, err, &valErr, raw)
		assert.Equal(t, "invalid-callback-url", valErr.Reason, raw)
	}
}

func TestParseBootstrapServers(t *testing.T) {
	servers, err := ParseBootstrapServers("")
	require.NoError(t, err)
	assert.Empty(t, servers)

	servers, err = ParseBootstrapServers("kafka:19092")
	require.NoError(t, err)
	assert.Equal(t, []string{"kafka:19092"}, servers)

	servers, err = ParseBootstrapServers("kafka-1:19092,kafka-2:19093,[::1]:9092")
	require.NoError(t, err)
	assert.Equal(t, []string{"kafka-1:19092", "kafka-2:19093", "[::1]:9092"}, servers)

	invalid := []string{
		"   ",
		"kafka",
		"http://kafka:19092",
		"kafka:0",
		"kafka:65536",
		"kafka:abc",
		"kafka:19092, kafka-2:19092",
		"kafka:19092,",
		",kafka:19092",
		"kafka:19092/path",
		"user@kafka:19092",
		"kafka:19092?foo=bar",
	}
	for _, raw := range invalid {
		_, err := ParseBootstrapServers(raw)
		var valErr *ValidationError
		require.ErrorAs(t, err, &valErr, raw)
		assert.Equal(t, "invalid-kafka-bootstrap", valErr.Reason, raw)
	}
}

func TestValidateTopic(t *testing.T) {
	got, err := ValidateTopic("stream.media.ingest-events.v1")
	require.NoError(t, err)
	assert.Equal(t, "stream.media.ingest-events.v1", got)

	for _, bad := range []string{"", ".", "..", "bad topic", "topic/slash", "topic$name"} {
		_, err := ValidateTopic(bad)
		var valErr *ValidationError
		require.ErrorAs(t, err, &valErr, bad)
		assert.Equal(t, "invalid-kafka-topic", valErr.Reason, bad)
	}
}

func TestParseHookConfig(t *testing.T) {
	ingestID := uuid.NewString()
	sourceID := uuid.NewString()
	baseEnv := map[string]string{
		"STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS": "kafka:19092",
		"STREAM_MEDIA_INGEST_TOPIC":            "stream.media.ingest-events.v1",
		"MTX_PATH":                             "ingest/" + ingestID,
		"MTX_SOURCE_ID":                        sourceID,
		"MTX_SOURCE_TYPE":                      "rtmpConn",
		"MTX_QUERY":                            "token=must-never-be-read",
	}

	cfg, err := ParseHookConfig("online", mapLookup(baseEnv))
	require.NoError(t, err)
	assert.False(t, cfg.Disabled)
	assert.Equal(t, "online", cfg.Action)
	assert.Equal(t, []string{"kafka:19092"}, cfg.BootstrapServers)
	assert.Equal(t, "stream.media.ingest-events.v1", cfg.Topic)
	assert.Equal(t, ingestID, cfg.IngestKeyID)
	assert.Equal(t, sourceID, cfg.SourceID)
	assert.Equal(t, "rtmpConn", cfg.SourceType)

	// Empty bootstrap disables hook cleanly for fixtures even without MTX_* variables.
	disabledCfg, err := ParseHookConfig("online", mapLookup(map[string]string{
		"STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS": "",
	}))
	require.NoError(t, err)
	assert.True(t, disabledCfg.Disabled)

	cases := []struct {
		name           string
		action         string
		overrides      map[string]string
		expectedReason string
	}{
		{
			name:           "invalid action",
			action:         "ready",
			expectedReason: "invalid-action",
		},
		{
			name:           "invalid ingest prefix",
			action:         "online",
			overrides:      map[string]string{"MTX_PATH": "invalid/" + uuid.NewString()},
			expectedReason: "invalid-ingest-path",
		},
		{
			name:           "live path rejected",
			action:         "online",
			overrides:      map[string]string{"MTX_PATH": "live/" + uuid.NewString()},
			expectedReason: "invalid-ingest-path",
		},
		{
			name:           "invalid ingest uuid",
			action:         "online",
			overrides:      map[string]string{"MTX_PATH": "ingest/not-a-uuid"},
			expectedReason: "invalid-source-metadata",
		},
		{
			name:           "invalid source id",
			action:         "online",
			overrides:      map[string]string{"MTX_SOURCE_ID": "bad"},
			expectedReason: "invalid-source-metadata",
		},
		{
			name:           "invalid source type",
			action:         "online",
			overrides:      map[string]string{"MTX_SOURCE_TYPE": "rtmpSource"},
			expectedReason: "invalid-source-type",
		},
		{
			name:           "bootstrap with scheme",
			action:         "online",
			overrides:      map[string]string{"STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS": "http://kafka:19092"},
			expectedReason: "invalid-kafka-bootstrap",
		},
		{
			name:           "bootstrap without port",
			action:         "online",
			overrides:      map[string]string{"STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS": "kafka"},
			expectedReason: "invalid-kafka-bootstrap",
		},
		{
			name:           "topic with space",
			action:         "online",
			overrides:      map[string]string{"STREAM_MEDIA_INGEST_TOPIC": "bad topic"},
			expectedReason: "invalid-kafka-topic",
		},
		{
			name:           "empty topic",
			action:         "online",
			overrides:      map[string]string{"STREAM_MEDIA_INGEST_TOPIC": ""},
			expectedReason: "invalid-kafka-topic",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := make(map[string]string, len(baseEnv))
			for k, v := range baseEnv {
				env[k] = v
			}
			for k, v := range tc.overrides {
				env[k] = v
			}
			_, err := ParseHookConfig(tc.action, mapLookup(env))
			var valErr *ValidationError
			require.True(t, errors.As(err, &valErr))
			assert.Equal(t, tc.expectedReason, valErr.Reason)
		})
	}
}

func TestParseEntrypointConfig(t *testing.T) {
	cfg, err := ParseEntrypointConfig(mapLookup(map[string]string{}))
	require.NoError(t, err)
	assert.Equal(t, DefaultControlBaseURL, cfg.ControlBaseURL)
	assert.Equal(t, DefaultStartupCallback, cfg.CallbackURL)

	fixtureCfg, err := ParseEntrypointConfig(mapLookup(map[string]string{
		"STREAM_MEDIA_STARTUP_CALLBACK_URL": "",
	}))
	require.NoError(t, err)
	assert.Equal(t, "", fixtureCfg.CallbackURL)

	_, err = ParseEntrypointConfig(mapLookup(map[string]string{
		"STREAM_MEDIA_STARTUP_CALLBACK_URL": "http://host.docker.internal:8082/restore?token=leak",
	}))
	var valErr *ValidationError
	require.ErrorAs(t, err, &valErr)
	assert.Equal(t, "invalid-callback-url", valErr.Reason)
}
