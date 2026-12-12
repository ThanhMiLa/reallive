package hook

import (
	"context"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

const (
	kafkaClientID   = "media-server-hook"
	minKafkaTimeout = 200 * time.Millisecond
)

type franzProducer struct {
	client *kgo.Client
}

// NewKafkaProducer builds a one-shot franz-go client matching the Media Server Kafka contract:
// acks=all, idempotence disabled, no auto topic creation, Murmur2 key partitioning,
// and retries managed explicitly by Runner so eventId stays identical across attempts.
func NewKafkaProducer(servers []string, timeout time.Duration) (Producer, error) {
	effectiveTimeout := max(timeout, minKafkaTimeout)

	client, err := kgo.NewClient(
		kgo.SeedBrokers(servers...),
		kgo.ClientID(kafkaClientID),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.DisableIdempotentWrite(),
		kgo.RecordRetries(0),
		kgo.UnknownTopicRetries(0),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
		kgo.DialTimeout(effectiveTimeout),
		kgo.ProduceRequestTimeout(effectiveTimeout),
	)
	if err != nil {
		return nil, &RejectedError{Reason: "kafka-client-config", Err: err}
	}
	return &franzProducer{client: client}, nil
}

func (p *franzProducer) Publish(ctx context.Context, topic string, key, value []byte) error {
	record := &kgo.Record{
		Topic: topic,
		Key:   key,
		Value: value,
	}
	return p.client.ProduceSync(ctx, record).FirstErr()
}

func (p *franzProducer) Close() {
	p.client.Close()
}
