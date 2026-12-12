package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kerr"

	"reallive/media-server/internal/config"
)

const (
	DefaultRequestTimeout = 2 * time.Second
	DefaultTotalTimeout   = 10 * time.Second
	DefaultMaxAttempts    = 3
	DefaultBaseBackoff    = 200 * time.Millisecond
	SchemaVersion         = 1
)

// IngestEvent matches docs/contracts/kafka/media-ingest-event.v1.json.
type IngestEvent struct {
	SchemaVersion int    `json:"schemaVersion"`
	EventID       string `json:"eventId"`
	EventType     string `json:"eventType"`
	Path          string `json:"path"`
	SourceID      string `json:"sourceId"`
	SourceType    string `json:"sourceType"`
	OccurredAt    string `json:"occurredAt"`
}

// Producer publishes a single ingest event record to Kafka.
type Producer interface {
	Publish(ctx context.Context, topic string, key, value []byte) error
	Close()
}

// ProducerFactory creates a Producer scoped to a single attempt timeout.
type ProducerFactory func(servers []string, timeout time.Duration) (Producer, error)

// RejectedError indicates a non-retriable broker or serialization failure.
type RejectedError struct {
	Reason string
	Err    error
}

func (e *RejectedError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Reason
}

func (e *RejectedError) Unwrap() error {
	return e.Err
}

// Runner validates hook inputs and publishes ingest lifecycle events with bounded retries.
type Runner struct {
	RequestTimeout  time.Duration
	TotalTimeout    time.Duration
	MaxAttempts     int
	BaseBackoff     time.Duration
	Now             func() time.Time
	NewEventID      func() string
	ProducerFactory ProducerFactory
	Stderr          io.Writer
}

// Run executes the hook action and returns a process exit code (0 or 1).
func (r *Runner) Run(ctx context.Context, action string, lookupEnv func(string) (string, bool)) int {
	stderr := r.stderr()

	cfg, err := config.ParseHookConfig(action, lookupEnv)
	if err != nil {
		var valErr *config.ValidationError
		if errors.As(err, &valErr) {
			fmt.Fprintf(stderr, "Media hook failed; reason=%s\n", valErr.Reason)
		} else {
			fmt.Fprintln(stderr, "Media hook failed; reason=unexpected-error")
		}
		return 1
	}
	if cfg.Disabled {
		return 0
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	idFn := r.NewEventID
	if idFn == nil {
		idFn = func() string { return uuid.NewString() }
	}
	factory := r.ProducerFactory
	if factory == nil {
		factory = NewKafkaProducer
	}

	event := IngestEvent{
		SchemaVersion: SchemaVersion,
		EventID:       idFn(),
		EventType:     strings.ToUpper(cfg.Action),
		Path:          config.IngestPathPrefix + cfg.IngestKeyID,
		SourceID:      cfg.SourceID,
		SourceType:    cfg.SourceType,
		OccurredAt:    nowFn().UTC().Format(time.RFC3339Nano),
	}

	body, err := json.Marshal(event)
	if err != nil {
		fmt.Fprintf(stderr, "Media event rejected; eventId=%s, reason=json-marshal\n", event.EventID)
		return 1
	}
	keyBytes := []byte(cfg.IngestKeyID)

	totalTimeout := r.totalTimeout()
	requestTimeout := r.requestTimeout()
	maxAttempts := r.maxAttempts()
	baseBackoff := r.baseBackoff()
	deadline := time.Now().Add(totalTimeout)

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return 0
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			fmt.Fprintln(stderr, "Media hook failed; reason=deadline-exceeded")
			return 1
		}

		attemptTimeout := min(requestTimeout, remaining)
		err := publishOnce(ctx, factory, cfg.BootstrapServers, cfg.Topic, keyBytes, body, attemptTimeout)
		if err == nil {
			return 0
		}
		if ctx.Err() != nil {
			return 0
		}
		if rejected, reason := classifyNonRetriable(err); rejected {
			fmt.Fprintf(stderr, "Media event rejected; eventId=%s, reason=%s\n", event.EventID, reason)
			return 1
		}

		if attempt+1 < maxAttempts {
			remaining = time.Until(deadline)
			if remaining <= 0 {
				fmt.Fprintln(stderr, "Media hook failed; reason=deadline-exceeded")
				return 1
			}
			sleepDuration := min(time.Duration(attempt+1)*baseBackoff, remaining)
			if !sleepWithContext(ctx, sleepDuration) {
				return 0
			}
		}
	}

	fmt.Fprintf(stderr, "Media event unavailable; eventId=%s\n", event.EventID)
	return 1
}

func publishOnce(
	parentCtx context.Context,
	factory ProducerFactory,
	servers []string,
	topic string,
	key, body []byte,
	timeout time.Duration,
) error {
	producer, err := factory(servers, timeout)
	if err != nil {
		return err
	}
	defer producer.Close()

	attemptCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	return producer.Publish(attemptCtx, topic, key, body)
}

func classifyNonRetriable(err error) (bool, string) {
	var rejected *RejectedError
	if errors.As(err, &rejected) {
		reason := rejected.Reason
		if reason == "" {
			reason = "rejected"
		}
		return true, reason
	}

	var kafkaErr *kerr.Error
	if errors.As(err, &kafkaErr) && !kafkaErr.Retriable {
		reason := kafkaErr.Message
		if reason == "" {
			reason = fmt.Sprintf("kafka-error-%d", kafkaErr.Code)
		}
		return true, reason
	}

	return false, ""
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *Runner) requestTimeout() time.Duration {
	if r.RequestTimeout > 0 {
		return r.RequestTimeout
	}
	return DefaultRequestTimeout
}

func (r *Runner) totalTimeout() time.Duration {
	if r.TotalTimeout > 0 {
		return r.TotalTimeout
	}
	return DefaultTotalTimeout
}

func (r *Runner) maxAttempts() int {
	if r.MaxAttempts > 0 {
		return r.MaxAttempts
	}
	return DefaultMaxAttempts
}

func (r *Runner) baseBackoff() time.Duration {
	if r.BaseBackoff > 0 {
		return r.BaseBackoff
	}
	return DefaultBaseBackoff
}

func (r *Runner) stderr() io.Writer {
	if r.Stderr != nil {
		return r.Stderr
	}
	return io.Discard
}
