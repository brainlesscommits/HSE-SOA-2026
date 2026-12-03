package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"

	"smart-warehouse/internal/eventwire"
	"smart-warehouse/internal/warehouse"
)

type metrics struct {
	registry    *prometheus.Registry
	lag         *prometheus.GaugeVec
	processed   *prometheus.CounterVec
	duration    prometheus.Histogram
	writeErrors prometheus.Counter
}

func newMetrics(isConsumer bool) *metrics {
	m := &metrics{
		registry: prometheus.NewRegistry(),
		lag: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "consumer_lag", Help: "Kafka end offset minus committed group offset.",
		}, []string{"partition"}),
	}
	m.registry.MustRegister(m.lag)
	if isConsumer {
		m.processed = prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "events_processed_total", Help: "Warehouse events applied successfully.",
		}, []string{"event_type"})
		for _, kind := range []string{
			warehouse.Received, warehouse.Shipped, warehouse.Moved, warehouse.Reserved,
			warehouse.Released, warehouse.Counted, warehouse.OrderCreated, warehouse.OrderCompleted,
		} {
			m.processed.WithLabelValues(kind)
		}
		m.duration = prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "event_processing_duration_seconds", Help: "Time from decoding through offset commit.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
		})
		m.writeErrors = prometheus.NewCounter(prometheus.CounterOpts{
			Name: "cassandra_write_errors_total", Help: "Failed Cassandra write attempts.",
		})
		m.registry.MustRegister(m.processed, m.duration, m.writeErrors)
	}
	return m
}

func (m *metrics) handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

func (m *metrics) monitorLag(ctx context.Context, admin *kadm.Client) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		attempt, cancel := context.WithTimeout(ctx, 4*time.Second)
		lag, err := readLag(attempt, admin)
		cancel()
		if err == nil {
			for partition, value := range lag {
				m.lag.WithLabelValues(strconv.FormatInt(int64(partition), 10)).Set(float64(value))
			}
		} else if ctx.Err() == nil {
			m.lag.Reset()
			slog.Warn("could not measure consumer lag", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func readLag(ctx context.Context, admin *kadm.Client) (map[int32]int64, error) {
	committed, err := admin.FetchOffsets(ctx, eventwire.Group)
	if err != nil && !errors.Is(err, kerr.GroupIDNotFound) {
		return nil, err
	}
	start, err := admin.ListStartOffsets(ctx, eventwire.Topic)
	if err != nil {
		return nil, err
	}
	end, err := admin.ListEndOffsets(ctx, eventwire.Topic)
	if err != nil {
		return nil, err
	}
	lag := make(map[int32]int64)
	if len(end[eventwire.Topic]) == 0 {
		return nil, fmt.Errorf("no end offsets for %s", eventwire.Topic)
	}
	for partition, latest := range end[eventwire.Topic] {
		if latest.Err != nil {
			return nil, latest.Err
		}
		earliest, ok := start.Lookup(eventwire.Topic, partition)
		if !ok {
			return nil, fmt.Errorf("no start offset for partition %d", partition)
		}
		if earliest.Err != nil {
			return nil, earliest.Err
		}
		offset, ok := committed.Lookup(eventwire.Topic, partition)
		if offset.Err != nil {
			return nil, offset.Err
		}
		position := earliest.Offset
		if ok {
			position = max(position, offset.At)
		}
		lag[partition] = max(0, latest.Offset-position)
	}
	return lag, nil
}
