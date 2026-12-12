package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
)

type publishedRecord struct {
	Servers []string
	Timeout time.Duration
	Topic   string
	Key     string
	Value   string
}

type fakeProducer struct {
	servers []string
	timeout time.Duration
	onPub   func(ctx context.Context, topic string, key, value []byte) error
	onClose func()
}

func (f *fakeProducer) Publish(ctx context.Context, topic string, key, value []byte) error {
	return f.onPub(ctx, topic, key, value)
}

func (f *fakeProducer) Close() {
	if f.onClose != nil {
		f.onClose()
	}
}

func baseHookEnv(ingestID, sourceID string) map[string]string {
	return map[string]string{
		"STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS": "kafka:19092",
		"STREAM_MEDIA_INGEST_TOPIC":            "stream.media.ingest-events.v1",
		"MTX_PATH":                             "ingest/" + ingestID,
		"MTX_SOURCE_ID":                        sourceID,
		"MTX_SOURCE_TYPE":                      "rtmpConn",
		"MTX_QUERY":                            "token=must-never-be-sent",
	}
}

func lookupMap(m map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := m[key]
		return v, ok
	}
}

func TestSingleShotPublishMatchesContractAndRedactsQuery(t *testing.T) {
	contractPath := filepath.Join("..", "..", "..", "docs", "contracts", "kafka", "media-ingest-event.v1.json")
	contractBytes, err := os.ReadFile(contractPath)
	require.NoError(t, err)
	var contract map[string]any
	require.NoError(t, json.Unmarshal(contractBytes, &contract))

	ingestID := uuid.NewString()
	sourceID := uuid.NewString()
	env := baseHookEnv(ingestID, sourceID)

	var records []publishedRecord
	closeCount := 0
	var stderr bytes.Buffer

	runner := &Runner{
		Stderr: &stderr,
		Now: func() time.Time {
			return time.Date(2026, 12, 12, 15, 30, 0, 123456000, time.UTC)
		},
		ProducerFactory: func(servers []string, timeout time.Duration) (Producer, error) {
			return &fakeProducer{
				servers: servers,
				timeout: timeout,
				onPub: func(_ context.Context, topic string, key, value []byte) error {
					records = append(records, publishedRecord{
						Servers: servers,
						Timeout: timeout,
						Topic:   topic,
						Key:     string(key),
						Value:   string(value),
					})
					return nil
				},
				onClose: func() { closeCount++ },
			}, nil
		},
	}

	code := runner.Run(context.Background(), "online", lookupMap(env))
	assert.Equal(t, 0, code, stderr.String())
	require.Len(t, records, 1)
	assert.Equal(t, 1, closeCount)

	rec := records[0]
	assert.Equal(t, "stream.media.ingest-events.v1", rec.Topic)
	assert.Equal(t, ingestID, rec.Key)
	assert.Equal(t, []string{"kafka:19092"}, rec.Servers)

	var event map[string]any
	require.NoError(t, json.Unmarshal([]byte(rec.Value), &event))
	assert.Len(t, event, len(contract))
	for key := range contract {
		assert.Contains(t, event, key)
	}
	assert.Equal(t, float64(1), event["schemaVersion"])
	assert.Equal(t, "ONLINE", event["eventType"])
	assert.Equal(t, "ingest/"+ingestID, event["path"])
	assert.Equal(t, sourceID, event["sourceId"])
	assert.Equal(t, "rtmpConn", event["sourceType"])
	assert.True(t, strings.HasSuffix(event["occurredAt"].(string), "Z"))
	_, err = uuid.Parse(event["eventId"].(string))
	assert.NoError(t, err)

	combined := rec.Value + stderr.String()
	assert.NotContains(t, combined, "must-never-be-sent")
	assert.NotContains(t, event, "MTX_QUERY")
}

func TestOfflineRTMPSEventPublished(t *testing.T) {
	ingestID := uuid.NewString()
	sourceID := uuid.NewString()
	env := baseHookEnv(ingestID, sourceID)
	env["MTX_SOURCE_TYPE"] = "rtmpsConn"

	var records []publishedRecord
	var stderr bytes.Buffer
	runner := &Runner{
		Stderr: &stderr,
		ProducerFactory: func(servers []string, timeout time.Duration) (Producer, error) {
			return &fakeProducer{
				onPub: func(_ context.Context, topic string, key, value []byte) error {
					records = append(records, publishedRecord{Topic: topic, Key: string(key), Value: string(value)})
					return nil
				},
			}, nil
		},
	}

	code := runner.Run(context.Background(), "offline", lookupMap(env))
	assert.Equal(t, 0, code, stderr.String())
	require.Len(t, records, 1)

	var event IngestEvent
	require.NoError(t, json.Unmarshal([]byte(records[0].Value), &event))
	assert.Equal(t, "OFFLINE", event.EventType)
	assert.Equal(t, "rtmpsConn", event.SourceType)
}

func TestTransientFailureRetriesThreeTimesWithIdenticalEventID(t *testing.T) {
	env := baseHookEnv(uuid.NewString(), uuid.NewString())

	var records []publishedRecord
	closeCount := 0
	var stderr bytes.Buffer

	runner := &Runner{
		BaseBackoff: 5 * time.Millisecond,
		Stderr:      &stderr,
		ProducerFactory: func(servers []string, timeout time.Duration) (Producer, error) {
			return &fakeProducer{
				onPub: func(_ context.Context, topic string, key, value []byte) error {
					records = append(records, publishedRecord{Topic: topic, Key: string(key), Value: string(value)})
					return errors.New("simulated-broker-unavailable")
				},
				onClose: func() { closeCount++ },
			}, nil
		},
	}

	code := runner.Run(context.Background(), "online", lookupMap(env))
	assert.Equal(t, 1, code)
	require.Len(t, records, 3)
	assert.Equal(t, 3, closeCount)

	eventIDs := make(map[string]struct{})
	for _, rec := range records {
		var event IngestEvent
		require.NoError(t, json.Unmarshal([]byte(rec.Value), &event))
		eventIDs[event.EventID] = struct{}{}
	}
	assert.Len(t, eventIDs, 1)
	assert.Contains(t, stderr.String(), "Media event unavailable; eventId=")
}

func TestNonRetriableKafkaErrorStopsWithoutRetry(t *testing.T) {
	env := baseHookEnv(uuid.NewString(), uuid.NewString())

	var records []publishedRecord
	closeCount := 0
	var stderr bytes.Buffer

	runner := &Runner{
		BaseBackoff: 5 * time.Millisecond,
		Stderr:      &stderr,
		ProducerFactory: func(servers []string, timeout time.Duration) (Producer, error) {
			return &fakeProducer{
				onPub: func(_ context.Context, topic string, key, value []byte) error {
					records = append(records, publishedRecord{Topic: topic, Key: string(key), Value: string(value)})
					return kerr.InvalidTopicException
				},
				onClose: func() { closeCount++ },
			}, nil
		},
	}

	code := runner.Run(context.Background(), "online", lookupMap(env))
	assert.Equal(t, 1, code)
	assert.Len(t, records, 1)
	assert.Equal(t, 1, closeCount)
	assert.Contains(t, stderr.String(), "Media event rejected; eventId=")
}

func TestEmptyBootstrapServersIsCleanNoop(t *testing.T) {
	env := baseHookEnv(uuid.NewString(), uuid.NewString())
	env["STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS"] = ""

	called := false
	var stderr bytes.Buffer
	runner := &Runner{
		Stderr: &stderr,
		ProducerFactory: func([]string, time.Duration) (Producer, error) {
			called = true
			return nil, errors.New("must not be called")
		},
	}

	code := runner.Run(context.Background(), "online", lookupMap(env))
	assert.Equal(t, 0, code)
	assert.False(t, called)
	assert.Empty(t, stderr.String())
}

func TestInvalidInputsFailWithoutCreatingProducer(t *testing.T) {
	base := baseHookEnv(uuid.NewString(), uuid.NewString())

	cases := []struct {
		overrides      map[string]string
		expectedReason string
	}{
		{map[string]string{"MTX_PATH": "invalid/" + uuid.NewString()}, "invalid-ingest-path"},
		{map[string]string{"MTX_PATH": "live/" + uuid.NewString()}, "invalid-ingest-path"},
		{map[string]string{"MTX_SOURCE_TYPE": "rtmpSource"}, "invalid-source-type"},
		{map[string]string{"STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS": "http://kafka:19092"}, "invalid-kafka-bootstrap"},
		{map[string]string{"STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS": "kafka"}, "invalid-kafka-bootstrap"},
		{map[string]string{"STREAM_MEDIA_INGEST_TOPIC": "bad topic"}, "invalid-kafka-topic"},
		{map[string]string{"STREAM_MEDIA_INGEST_TOPIC": ""}, "invalid-kafka-topic"},
	}

	for _, tc := range cases {
		env := make(map[string]string, len(base))
		for k, v := range base {
			env[k] = v
		}
		for k, v := range tc.overrides {
			env[k] = v
		}

		called := false
		var stderr bytes.Buffer
		runner := &Runner{
			Stderr: &stderr,
			ProducerFactory: func([]string, time.Duration) (Producer, error) {
				called = true
				return nil, nil
			},
		}

		code := runner.Run(context.Background(), "online", lookupMap(env))
		assert.Equal(t, 1, code)
		assert.False(t, called)
		assert.Contains(t, stderr.String(), "Media hook failed; reason="+tc.expectedReason)
	}
}

func TestSignalCancellationExitsZeroCleanly(t *testing.T) {
	env := baseHookEnv(uuid.NewString(), uuid.NewString())
	ctx, cancel := context.WithCancel(context.Background())

	var stderr bytes.Buffer
	var once sync.Once
	runner := &Runner{
		BaseBackoff: time.Second,
		Stderr:      &stderr,
		ProducerFactory: func([]string, time.Duration) (Producer, error) {
			return &fakeProducer{
				onPub: func(pubCtx context.Context, _ string, _, _ []byte) error {
					once.Do(cancel)
					<-pubCtx.Done()
					return pubCtx.Err()
				},
			}, nil
		},
	}

	code := runner.Run(ctx, "online", lookupMap(env))
	assert.Equal(t, 0, code)
	assert.Empty(t, stderr.String())
}

func TestNewKafkaProducerValidatesDefaultAndMinimumTimeouts(t *testing.T) {
	for _, timeout := range []time.Duration{50 * time.Millisecond, DefaultRequestTimeout, DefaultTotalTimeout} {
		producer, err := NewKafkaProducer([]string{"127.0.0.1:19092"}, timeout)
		require.NoError(t, err, "timeout=%s", timeout)
		producer.Close()
	}
}
