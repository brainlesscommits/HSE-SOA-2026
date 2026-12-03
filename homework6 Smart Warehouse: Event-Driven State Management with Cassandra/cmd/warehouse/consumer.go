package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"smart-warehouse/internal/eventwire"
	"smart-warehouse/internal/warehouse"
)

type consumer struct {
	kafka    *kgo.Client
	db       *warehouse.Cassandra
	registry *eventwire.Registry
	metrics  *metrics
}

func runConsumer(ctx context.Context, db *warehouse.Cassandra) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	registry, err := eventwire.Open(ctx, registryURL(), false)
	if err != nil {
		return err
	}
	client, err := kafkaClient(
		kgo.ConsumerGroup(eventwire.Group),
		kgo.ConsumeTopics(eventwire.Topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
		kgo.ProducerBatchMaxBytes(dlqBatchBytes),
		kgo.BlockRebalanceOnPoll(),
		kgo.RebalanceTimeout(90*time.Second),
	)
	if err != nil {
		return err
	}
	defer client.CloseAllowingRebalance()
	c := consumer{kafka: client, db: db, registry: registry, metrics: newMetrics(true)}
	go c.metrics.monitorLag(ctx, kadm.NewClient(client))

	mux := http.NewServeMux()
	mux.Handle("GET /health", healthHandler(client.Ping, db.Health))
	mux.Handle("GET /metrics", c.metrics.handler())
	httpDone := make(chan error, 1)
	go func() {
		httpDone <- serve(ctx, mux)
		cancel()
	}()
	err = c.consume(ctx)
	cancel()
	if httpErr := <-httpDone; httpErr != nil {
		return httpErr
	}
	return err
}

func (c consumer) consume(ctx context.Context) error {
	for ctx.Err() == nil {
		fetches := c.kafka.PollRecords(ctx, 1)
		if err := fetches.Err(); err != nil {
			c.kafka.AllowRebalance()
			return err
		}
		records := fetches.RecordIter()
		if records.Done() {
			c.kafka.AllowRebalance()
			continue
		}
		err := c.consumeRecord(ctx, records.Next())
		c.kafka.AllowRebalance()
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (c consumer) consumeRecord(ctx context.Context, record *kgo.Record) error {
	if record.Partition != 0 {
		return fmt.Errorf("unexpected partition %d in %s", record.Partition, record.Topic)
	}
	started := time.Now()
	defer func() { c.metrics.duration.Observe(time.Since(started).Seconds()) }()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	event, version, decodeErr := c.registry.Decode(record.Value)
	var outcome string
	for {
		var err error
		outcome, err = c.process(ctx, record, event, version, decodeErr)
		if err == nil {
			break
		}
		if errors.Is(err, warehouse.ErrWrite) {
			c.metrics.writeErrors.Inc()
		}
		slog.Warn("processing retry", "partition", record.Partition, "offset", record.Offset, "error", err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("processing offset %d: %w", record.Offset, err)
		case <-time.After(time.Second):
		}
	}
	if outcome == warehouse.Applied {
		c.metrics.processed.WithLabelValues(event.Type).Inc()
	}
	if err := c.kafka.CommitRecords(ctx, record); err != nil {
		return fmt.Errorf("commit offset %d: %w", record.Offset, err)
	}
	slog.Info("event processed", "event_id", event.ID, "event_type", event.Type, "schema_version", version,
		"partition", record.Partition, "offset", record.Offset, "outcome", outcome)
	return nil
}

func (c consumer) process(ctx context.Context, record *kgo.Record, event warehouse.Event, version int, decodeErr error) (string, error) {
	plan, err := c.db.LoadPlan(ctx, record.Partition, record.Offset)
	if err != nil {
		return "", err
	}
	if plan.Outcome == "" {
		if decodeErr != nil {
			plan = warehouse.Reject("DECODE_ERROR", decodeErr)
		} else {
			plan, err = warehouse.BuildPlan(ctx, c.db, event)
			if err != nil {
				return "", err
			}
		}
		plan, err = c.db.SavePlan(ctx, record.Partition, record.Offset, plan)
		if err != nil {
			return "", err
		}
	}
	switch plan.Outcome {
	case warehouse.Applied, warehouse.Stale:
		err = c.db.Apply(ctx, event, version, record.Partition, record.Offset, plan)
	case warehouse.Rejected:
		var original *warehouse.Event
		if decodeErr == nil {
			original = &event
		}
		err = c.publishDLQ(ctx, record, original, version, plan)
	case warehouse.Duplicate:
	default:
		err = fmt.Errorf("unknown processing outcome %q", plan.Outcome)
	}
	return plan.Outcome, err
}

type kafkaMetadata struct {
	Topic     string             `json:"topic"`
	Partition int32              `json:"partition"`
	Offset    int64              `json:"offset"`
	Timestamp time.Time          `json:"timestamp"`
	Key       []byte             `json:"key_base64"`
	Headers   []kgo.RecordHeader `json:"headers,omitempty"`
}

type deadLetter struct {
	OriginalEvent *warehouse.Event `json:"original_event"`
	OriginalValue []byte           `json:"original_value_base64"`
	SchemaVersion int              `json:"schema_version"`
	ErrorCode     string           `json:"error_code"`
	ErrorReason   string           `json:"error_reason"`
	FailedAt      time.Time        `json:"failed_at"`
	Kafka         kafkaMetadata    `json:"kafka_metadata"`
}

func (c consumer) publishDLQ(ctx context.Context, record *kgo.Record, event *warehouse.Event, version int, plan warehouse.Plan) error {
	entry := deadLetter{
		OriginalEvent: event, OriginalValue: record.Value, SchemaVersion: version,
		ErrorCode: plan.ErrorCode, ErrorReason: plan.ErrorReason, FailedAt: time.Now().UTC(),
		Kafka: kafkaMetadata{Topic: record.Topic, Partition: record.Partition, Offset: record.Offset,
			Timestamp: record.Timestamp, Key: record.Key, Headers: record.Headers},
	}
	value, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	key := fmt.Sprintf("%s:%d:%d", record.Topic, record.Partition, record.Offset)
	return c.kafka.ProduceSync(ctx, &kgo.Record{Topic: eventwire.DLQ, Key: []byte(key), Value: value}).FirstErr()
}
