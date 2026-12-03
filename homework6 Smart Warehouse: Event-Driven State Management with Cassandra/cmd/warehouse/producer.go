package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"

	"smart-warehouse/internal/eventwire"
	"smart-warehouse/internal/warehouse"
)

func eventHandler(client *kgo.Client, registry *eventwire.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		version := 2
		if value := r.URL.Query().Get("version"); value != "" {
			var err error
			version, err = strconv.Atoi(value)
			if err != nil || (version != 1 && version != 2) {
				http.Error(w, "version must be 1 or 2", http.StatusBadRequest)
				return
			}
		}
		var event warehouse.Event
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&event); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			http.Error(w, "expected exactly one JSON event", http.StatusBadRequest)
			return
		}
		if event.ID == "" {
			event.ID = uuid.NewString()
		}
		if event.Timestamp == "" {
			event.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
		}
		value, err := registry.Encode(version, event)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		record := &kgo.Record{Topic: eventwire.Topic, Key: []byte(event.ID), Value: value}
		if err := client.ProduceSync(r.Context(), record).FirstErr(); err != nil {
			slog.Error("publish event", "event_id", event.ID, "error", err)
			http.Error(w, "Kafka publish failed", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"event_id": event.ID, "partition": record.Partition, "offset": record.Offset,
			"schema_version": version, "timestamp": event.Timestamp,
		})
	}
}
