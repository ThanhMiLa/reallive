//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"reallive/media-server/internal/hook"
)

func reserveFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func startKafkaContainer(t *testing.T) (string, func()) {
	t.Helper()
	ctx := context.Background()
	port := reserveFreePort(t)
	portStr := strconv.Itoa(port)

	req := testcontainers.ContainerRequest{
		Image:        "apache/kafka:4.2.1",
		ExposedPorts: []string{"9092/tcp"},
		Env: map[string]string{
			"KAFKA_NODE_ID":                                          "1",
			"KAFKA_PROCESS_ROLES":                                    "broker,controller",
			"CLUSTER_ID":                                             "MkU3OEVBNTcwNTJENDM2Qk",
			"KAFKA_LISTENERS":                                        "EXTERNAL://:9092,CONTROLLER://:29093",
			"KAFKA_ADVERTISED_LISTENERS":                             "EXTERNAL://127.0.0.1:" + portStr,
			"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":                   "EXTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT",
			"KAFKA_INTER_BROKER_LISTENER_NAME":                       "EXTERNAL",
			"KAFKA_CONTROLLER_LISTENER_NAMES":                        "CONTROLLER",
			"KAFKA_CONTROLLER_QUORUM_VOTERS":                         "1@localhost:29093",
			"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":                 "1",
			"KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR":         "1",
			"KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":                    "1",
			"KAFKA_SHARE_COORDINATOR_STATE_TOPIC_REPLICATION_FACTOR": "1",
			"KAFKA_SHARE_COORDINATOR_STATE_TOPIC_MIN_ISR":            "1",
			"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS":                 "0",
			"KAFKA_AUTO_CREATE_TOPICS_ENABLE":                        "false",
		},
		HostConfigModifier: func(hc *container.HostConfig) {
			hc.PortBindings = network.PortMap{
				network.MustParsePort("9092/tcp"): []network.PortBinding{
					{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: portStr},
				},
			}
		},
		WaitingFor: wait.ForLog("Kafka Server started").WithStartupTimeout(60 * time.Second),
	}

	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	require.NoError(t, err)

	return "127.0.0.1:" + portStr, func() {
		termCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = ctr.Terminate(termCtx)
	}
}

func createTopic(t *testing.T, broker, topic string, partitions int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client, err := kgo.NewClient(kgo.SeedBrokers(broker))
	require.NoError(t, err)
	defer client.Close()

	req := kmsg.NewPtrCreateTopicsRequest()
	req.TimeoutMillis = 10000
	tReq := kmsg.NewCreateTopicsRequestTopic()
	tReq.Topic = topic
	tReq.NumPartitions = partitions
	tReq.ReplicationFactor = 1
	req.Topics = append(req.Topics, tReq)

	resp, err := req.RequestWith(ctx, client)
	require.NoError(t, err)
	require.Len(t, resp.Topics, 1)
	require.Equal(t, int16(0), resp.Topics[0].ErrorCode, "topic creation error: %v", resp.Topics[0].ErrorMessage)
}

func TestKafkaHookPublishesOnlineOfflineWithConsistentPartitioning(t *testing.T) {
	broker, cleanup := startKafkaContainer(t)
	defer cleanup()

	topic := "stream.media.ingest-events.v1"
	createTopic(t, broker, topic, 3)

	ingestKeyID := uuid.NewString()
	sourceID := uuid.NewString()
	env := map[string]string{
		"STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS": broker,
		"STREAM_MEDIA_INGEST_TOPIC":            topic,
		"MTX_PATH":                             "ingest/" + ingestKeyID,
		"MTX_SOURCE_ID":                        sourceID,
		"MTX_SOURCE_TYPE":                      "rtmpConn",
		"MTX_QUERY":                            "token=super-secret-jwt",
	}
	lookup := func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	}

	var stderr bytes.Buffer
	runner := &hook.Runner{Stderr: &stderr}

	require.Equal(t, 0, runner.Run(context.Background(), "online", lookup), stderr.String())

	env["MTX_SOURCE_TYPE"] = "rtmpsConn"
	require.Equal(t, 0, runner.Run(context.Background(), "offline", lookup), stderr.String())

	// Consume back both records and verify contract, key, partition affinity, and redaction.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	consumer, err := kgo.NewClient(
		kgo.SeedBrokers(broker),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
	)
	require.NoError(t, err)
	defer consumer.Close()

	var consumed []*kgo.Record
	for len(consumed) < 2 {
		fetches := consumer.PollFetches(ctx)
		require.NoError(t, fetches.Err())
		fetches.EachRecord(func(rec *kgo.Record) {
			consumed = append(consumed, rec)
		})
	}

	require.Len(t, consumed, 2)
	assert.Equal(t, ingestKeyID, string(consumed[0].Key))
	assert.Equal(t, ingestKeyID, string(consumed[1].Key))
	assert.Equal(t, consumed[0].Partition, consumed[1].Partition, "same ingestKeyId must map to identical partition")

	var ev1, ev2 hook.IngestEvent
	require.NoError(t, json.Unmarshal(consumed[0].Value, &ev1))
	require.NoError(t, json.Unmarshal(consumed[1].Value, &ev2))

	assert.Equal(t, 1, ev1.SchemaVersion)
	assert.Equal(t, "ONLINE", ev1.EventType)
	assert.Equal(t, "ingest/"+ingestKeyID, ev1.Path)
	assert.Equal(t, sourceID, ev1.SourceID)
	assert.Equal(t, "rtmpConn", ev1.SourceType)
	assert.NotContains(t, string(consumed[0].Value), "super-secret-jwt")

	assert.Equal(t, 1, ev2.SchemaVersion)
	assert.Equal(t, "OFFLINE", ev2.EventType)
	assert.Equal(t, "rtmpsConn", ev2.SourceType)
	assert.NotEqual(t, ev1.EventID, ev2.EventID)

	// Missing topic with auto-create disabled must fail cleanly without creating topic.
	stderr.Reset()
	env["STREAM_MEDIA_INGEST_TOPIC"] = "stream.media.missing-topic.v1"
	failRunner := &hook.Runner{
		RequestTimeout: 1500 * time.Millisecond,
		TotalTimeout:   5 * time.Second,
		BaseBackoff:    50 * time.Millisecond,
		Stderr:         &stderr,
	}
	code := failRunner.Run(context.Background(), "online", lookup)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), fmt.Sprintf("eventId="))
}
