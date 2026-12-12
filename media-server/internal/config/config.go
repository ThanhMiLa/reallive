package config

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

const (
	DefaultBootstrapServers = "kafka:19092"
	DefaultIngestTopic      = "stream.media.ingest-events.v1"
	DefaultControlBaseURL   = "http://127.0.0.1:9997"
	DefaultStartupCallback  = "http://host.docker.internal:8082/stream/internal/api/media/restore-ingest-paths"
	IngestPathPrefix        = "ingest/"
)

var topicPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,249}$`)

// ValidationError carries a sanitized failure reason safe for stderr logs.
type ValidationError struct {
	Reason string
}

func (e *ValidationError) Error() string {
	return e.Reason
}

// HookConfig holds validated settings for a single RTMP online/offline hook invocation.
type HookConfig struct {
	Action           string
	Disabled         bool
	BootstrapServers []string
	Topic            string
	IngestKeyID      string
	SourceID         string
	SourceType       string
}

// EntrypointConfig holds validated HTTP endpoints for startup ingest recovery.
type EntrypointConfig struct {
	ControlBaseURL string
	CallbackURL    string
}

// ValidateHTTPURL ensures a callback or control endpoint is a clean http(s) URL
// without credentials, query strings, or fragments.
func ValidateHTTPURL(raw string) (string, error) {
	if raw == "" || raw != strings.TrimSpace(raw) || strings.ContainsAny(raw, "?#") {
		return "", &ValidationError{Reason: "invalid-callback-url"}
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", &ValidationError{Reason: "invalid-callback-url"}
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Hostname() == "" ||
		parsed.User != nil ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return "", &ValidationError{Reason: "invalid-callback-url"}
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return "", &ValidationError{Reason: "invalid-callback-url"}
	}
	if rawPort := parsed.Port(); rawPort != "" {
		if _, err := parsePort(rawPort); err != nil {
			return "", &ValidationError{Reason: "invalid-callback-url"}
		}
	}
	return raw, nil
}

// ParseBootstrapServers parses a comma-separated host:port list.
// An empty string returns nil, nil to support explicit fixture no-op mode.
func ParseBootstrapServers(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	if strings.TrimSpace(raw) == "" {
		return nil, &ValidationError{Reason: "invalid-kafka-bootstrap"}
	}

	parts := strings.Split(raw, ",")
	servers := make([]string, 0, len(parts))
	for _, item := range parts {
		if item == "" || item != strings.TrimSpace(item) ||
			strings.Contains(item, "://") || strings.ContainsAny(item, "/?#@") {
			return nil, &ValidationError{Reason: "invalid-kafka-bootstrap"}
		}
		host, rawPort, err := net.SplitHostPort(item)
		if err != nil || host == "" || rawPort == "" {
			return nil, &ValidationError{Reason: "invalid-kafka-bootstrap"}
		}
		if _, err := parsePort(rawPort); err != nil {
			return nil, &ValidationError{Reason: "invalid-kafka-bootstrap"}
		}
		parsed, err := url.Parse("//" + item)
		if err != nil || parsed.Hostname() == "" || parsed.Path != "" ||
			parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
			return nil, &ValidationError{Reason: "invalid-kafka-bootstrap"}
		}
		servers = append(servers, item)
	}
	return servers, nil
}

// ValidateTopic enforces Kafka topic naming constraints.
func ValidateTopic(raw string) (string, error) {
	if raw == "." || raw == ".." || !topicPattern.MatchString(raw) {
		return "", &ValidationError{Reason: "invalid-kafka-topic"}
	}
	return raw, nil
}

// ParseHookConfig validates the hook action and MediaMTX/Kafka environment variables.
// MTX_QUERY is intentionally never read or logged.
func ParseHookConfig(action string, lookupEnv func(string) (string, bool)) (HookConfig, error) {
	if action != "online" && action != "offline" {
		return HookConfig{}, &ValidationError{Reason: "invalid-action"}
	}

	rawServers, ok := lookupEnv("STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS")
	if !ok {
		rawServers = DefaultBootstrapServers
	}
	servers, err := ParseBootstrapServers(rawServers)
	if err != nil {
		return HookConfig{}, err
	}
	if len(servers) == 0 {
		return HookConfig{
			Action:   action,
			Disabled: true,
		}, nil
	}

	rawTopic, ok := lookupEnv("STREAM_MEDIA_INGEST_TOPIC")
	if !ok {
		rawTopic = DefaultIngestTopic
	}
	topic, err := ValidateTopic(rawTopic)
	if err != nil {
		return HookConfig{}, err
	}

	rawPath, _ := lookupEnv("MTX_PATH")
	if !strings.HasPrefix(rawPath, IngestPathPrefix) {
		return HookConfig{}, &ValidationError{Reason: "invalid-ingest-path"}
	}
	ingestKeyID, err := parseCanonicalUUID(strings.TrimPrefix(rawPath, IngestPathPrefix))
	if err != nil {
		return HookConfig{}, &ValidationError{Reason: "invalid-source-metadata"}
	}

	rawSourceID, ok := lookupEnv("MTX_SOURCE_ID")
	if !ok {
		return HookConfig{}, &ValidationError{Reason: "invalid-source-metadata"}
	}
	sourceID, err := parseCanonicalUUID(rawSourceID)
	if err != nil {
		return HookConfig{}, &ValidationError{Reason: "invalid-source-metadata"}
	}

	sourceType, _ := lookupEnv("MTX_SOURCE_TYPE")
	if sourceType != "rtmpConn" && sourceType != "rtmpsConn" {
		return HookConfig{}, &ValidationError{Reason: "invalid-source-type"}
	}

	return HookConfig{
		Action:           action,
		BootstrapServers: servers,
		Topic:            topic,
		IngestKeyID:      ingestKeyID,
		SourceID:         sourceID,
		SourceType:       sourceType,
	}, nil
}

// ParseEntrypointConfig validates MediaMTX Control API and startup callback URLs.
func ParseEntrypointConfig(lookupEnv func(string) (string, bool)) (EntrypointConfig, error) {
	rawControl, ok := lookupEnv("MEDIA_CONTROL_BASE_URL")
	if !ok {
		rawControl = DefaultControlBaseURL
	}
	controlURL, err := ValidateHTTPURL(rawControl)
	if err != nil {
		return EntrypointConfig{}, err
	}

	rawCallback, ok := lookupEnv("STREAM_MEDIA_STARTUP_CALLBACK_URL")
	if !ok {
		rawCallback = DefaultStartupCallback
	}
	callbackURL := ""
	if rawCallback != "" {
		callbackURL, err = ValidateHTTPURL(rawCallback)
		if err != nil {
			return EntrypointConfig{}, err
		}
	}

	return EntrypointConfig{
		ControlBaseURL: controlURL,
		CallbackURL:    callbackURL,
	}, nil
}

func parsePort(raw string) (int, error) {
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid port")
	}
	return port, nil
}

func parseCanonicalUUID(raw string) (string, error) {
	if len(raw) != 36 && len(raw) != 32 {
		return "", fmt.Errorf("invalid uuid length")
	}
	if strings.HasPrefix(raw, "{") || strings.HasPrefix(strings.ToLower(raw), "urn:") {
		return "", fmt.Errorf("unsupported uuid format")
	}
	parsed, err := uuid.Parse(raw)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}
