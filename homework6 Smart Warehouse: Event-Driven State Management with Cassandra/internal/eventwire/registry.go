package eventwire

import (
	"bytes"
	"context"
	"embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/hamba/avro/v2"

	"smart-warehouse/internal/warehouse"
)

const (
	Topic   = "warehouse-events"
	DLQ     = "warehouse-events-dlq"
	Group   = "warehouse-state-consumer"
	subject = Topic + "-value"
)

//go:embed schemas/*.avsc
var schemas embed.FS

var avroCodec = avro.Config{MaxSliceAllocSize: 1024}.Freeze()

type schemaVersion struct {
	ID     uint32 `json:"id"`
	Schema string `json:"schema"`
}

type codec struct {
	version int
	id      uint32
	schema  avro.Schema
}

type Registry struct {
	byVersion map[int]codec
	byID      map[uint32]codec
}

type registryClient struct {
	url  string
	http *http.Client
}

func Open(ctx context.Context, url string, register bool) (*Registry, error) {
	client := registryClient{
		url: strings.TrimRight(url, "/"), http: &http.Client{Timeout: 5 * time.Second},
	}
	if register {
		if err := client.request(ctx, http.MethodPut, "/config/"+subject,
			map[string]string{"compatibility": "BACKWARD"}, nil); err != nil {
			return nil, err
		}
	}
	registry := &Registry{byVersion: make(map[int]codec), byID: make(map[uint32]codec)}
	for _, version := range []int{1, 2} {
		definition, err := schemas.ReadFile(fmt.Sprintf("schemas/warehouse-event-v%d.avsc", version))
		if err != nil {
			return nil, err
		}
		expected, err := avro.Parse(string(definition))
		if err != nil {
			return nil, err
		}
		if register {
			err = client.request(ctx, http.MethodPost, "/subjects/"+subject+"/versions",
				map[string]string{"schema": string(definition), "schemaType": "AVRO"}, nil)
			if err != nil {
				return nil, err
			}
		}

		var registered schemaVersion
		path := fmt.Sprintf("/subjects/%s/versions/%d", subject, version)
		if err := client.request(ctx, http.MethodGet, path, nil, &registered); err != nil {
			return nil, err
		}
		schema, err := avro.Parse(registered.Schema)
		if err != nil {
			return nil, err
		}
		if registered.ID == 0 || schema.Fingerprint() != expected.Fingerprint() {
			return nil, fmt.Errorf("unexpected schema at %s", path)
		}
		entry := codec{version: version, id: registered.ID, schema: schema}
		registry.byVersion[version] = entry
		registry.byID[entry.id] = entry
	}
	return registry, nil
}

func (r registryClient) request(ctx context.Context, method, path string, body any, dest any) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, r.url+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/vnd.schemaregistry.v1+json")
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("schema registry %s %s: %s %s", method, path, resp.Status, detail)
	}
	if dest == nil {
		_, err := io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(dest)
}

func (r *Registry) Encode(version int, e warehouse.Event) ([]byte, error) {
	entry, ok := r.byVersion[version]
	if !ok {
		return nil, fmt.Errorf("unsupported schema version %d", version)
	}
	if version == 1 && e.SupplierID != nil {
		return nil, fmt.Errorf("supplier_id requires schema version 2")
	}
	payload, err := avroCodec.Marshal(entry.schema, e)
	if err != nil {
		return nil, err
	}
	header := make([]byte, 5, 5+len(payload))
	binary.BigEndian.PutUint32(header[1:], entry.id)
	return append(header, payload...), nil
}

func (r *Registry) Decode(value []byte) (warehouse.Event, int, error) {
	var event warehouse.Event
	if len(value) < 5 || value[0] != 0 {
		return event, 0, fmt.Errorf("invalid Confluent Avro frame")
	}
	id := binary.BigEndian.Uint32(value[1:5])
	entry, ok := r.byID[id]
	if !ok {
		return event, 0, fmt.Errorf("unsupported schema ID %d", id)
	}
	if err := avroCodec.Unmarshal(entry.schema, value[5:], &event); err != nil {
		return warehouse.Event{}, entry.version, err
	}
	if entry.version == 1 {
		event.SupplierID = nil
	}
	return event, entry.version, nil
}
