package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"

	"smart-warehouse/internal/eventwire"
	"smart-warehouse/internal/warehouse"
)

const dlqBatchBytes = 8 << 20

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) != 2 {
		slog.Error("usage: warehouse {init-kafka|migrate|producer|consumer|lag-exporter}")
		os.Exit(2)
	}
	if err := run(ctx, os.Args[1]); err != nil && ctx.Err() == nil {
		slog.Error("service stopped", "role", os.Args[1], "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, role string) error {
	if role == "migrate" || role == "consumer" {
		db, err := warehouse.OpenCassandra(strings.Split(env("CASSANDRA_HOSTS", "localhost"), ","))
		if err != nil {
			return err
		}
		defer db.Close()
		if role == "migrate" {
			return db.Migrate(ctx)
		}
		return runConsumer(ctx, db)
	}

	client, err := kafkaClient()
	if err != nil {
		return err
	}
	defer client.Close()
	switch role {
	case "init-kafka":
		return initKafka(ctx, client)
	case "producer":
		registry, err := eventwire.Open(ctx, registryURL(), false)
		if err != nil {
			return err
		}
		mux := http.NewServeMux()
		mux.Handle("GET /health", healthHandler(client.Ping))
		mux.HandleFunc("POST /events", eventHandler(client, registry))
		return serve(ctx, mux)
	case "lag-exporter":
		metrics := newMetrics(false)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go metrics.monitorLag(ctx, kadm.NewClient(client))
		return serve(ctx, metrics.handler())
	default:
		return fmt.Errorf("unknown role %q", role)
	}
}

func kafkaClient(opts ...kgo.Opt) (*kgo.Client, error) {
	common := []kgo.Opt{
		kgo.SeedBrokers(strings.Split(env("KAFKA_BROKERS", "localhost:19092"), ",")...),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProduceRequestTimeout(5 * time.Second),
		kgo.RecordDeliveryTimeout(15 * time.Second),
	}
	return kgo.NewClient(append(common, opts...)...)
}

func initKafka(ctx context.Context, client *kgo.Client) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	admin := kadm.NewClient(client)
	for _, topic := range []string{eventwire.Topic, eventwire.DLQ} {
		_, err := admin.CreateTopic(ctx, 1, 1, nil, topic)
		if err != nil && !errors.Is(err, kerr.TopicAlreadyExists) {
			return fmt.Errorf("create %s: %w", topic, err)
		}
	}
	configs, err := admin.AlterTopicConfigs(ctx, []kadm.AlterConfig{{
		Op: kadm.SetConfig, Name: "max.message.bytes", Value: kadm.StringPtr(strconv.Itoa(dlqBatchBytes)),
	}}, eventwire.DLQ)
	if err != nil {
		return err
	}
	dlqConfig, err := configs.On(eventwire.DLQ, nil)
	if err != nil {
		return err
	}
	if dlqConfig.Err != nil {
		return fmt.Errorf("configure DLQ: %w", dlqConfig.Err)
	}
	details, err := admin.ListTopics(ctx, eventwire.Topic)
	if err != nil {
		return err
	}
	entry := details[eventwire.Topic]
	if entry.Err != nil {
		return entry.Err
	}
	if len(entry.Partitions) != 1 {
		return fmt.Errorf("%s must have exactly one partition", eventwire.Topic)
	}
	_, err = eventwire.Open(ctx, registryURL(), true)
	return err
}

func registryURL() string {
	return env("SCHEMA_REGISTRY_URL", "http://localhost:8085")
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func serve(ctx context.Context, handler http.Handler) error {
	server := &http.Server{Addr: env("HTTP_ADDR", ":8080"), Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	errs := make(chan error, 1)
	go func() { errs <- server.ListenAndServe() }()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

func healthHandler(checks ...func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		for _, check := range checks {
			if err := check(ctx); err != nil {
				http.Error(w, "dependency unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte("ok\n"))
	}
}
