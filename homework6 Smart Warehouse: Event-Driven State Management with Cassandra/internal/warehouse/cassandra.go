package warehouse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gocql/gocql"

	"smart-warehouse/migrations"
)

var ErrWrite = errors.New("Cassandra write failed")

type Cassandra struct {
	session *gocql.Session
}

func OpenCassandra(hosts []string) (*Cassandra, error) {
	cluster := gocql.NewCluster(hosts...)
	cluster.Consistency = gocql.Quorum
	cluster.SerialConsistency = gocql.Serial
	cluster.ConnectTimeout = 5 * time.Second
	cluster.Timeout = 5 * time.Second
	cluster.PoolConfig.HostSelectionPolicy = gocql.DCAwareRoundRobinPolicy("dc1")
	session, err := cluster.CreateSession()
	if err != nil {
		return nil, err
	}
	return &Cassandra{session: session}, nil
}

func (db *Cassandra) Close() {
	db.session.Close()
}

func (db *Cassandra) Migrate(ctx context.Context) error {
	files, err := migrations.Files.ReadDir(".")
	if err != nil {
		return err
	}
	for _, file := range files {
		sql, err := migrations.Files.ReadFile(file.Name())
		if err != nil {
			return err
		}
		if file.Name() == "002_supplier.cql" {
			var column string
			err := db.session.Query(`SELECT column_name FROM system_schema.columns
				WHERE keyspace_name = 'warehouse' AND table_name = 'processed_events'
				AND column_name = 'supplier_id'`).WithContext(ctx).Scan(&column)
			if err == nil {
				continue
			}
			if !errors.Is(err, gocql.ErrNotFound) {
				return err
			}
		}
		for _, raw := range strings.Split(string(sql), ";") {
			statement := strings.TrimSpace(raw)
			if statement == "" {
				continue
			}
			if err := db.session.Query(statement).WithContext(ctx).Exec(); err != nil {
				return fmt.Errorf("migration %s: %w", file.Name(), err)
			}
			if err := db.session.AwaitSchemaAgreement(ctx); err != nil {
				return fmt.Errorf("await schema agreement: %w", err)
			}
		}
		slog.Info("migration applied", "file", file.Name())
	}
	return nil
}

func (db *Cassandra) Health(ctx context.Context) error {
	_, err := db.Seen(ctx, "health-probe")
	return err
}

func (db *Cassandra) Seen(ctx context.Context, id string) (bool, error) {
	var found string
	err := db.session.Query(`SELECT event_id FROM warehouse.processed_events WHERE event_id = ?`, id).
		WithContext(ctx).Scan(&found)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (db *Cassandra) Product(ctx context.Context, id string) (Product, error) {
	p := Product{ID: id}
	err := db.session.Query(`SELECT total_available, total_reserved, last_event_at_ns
		FROM warehouse.inventory_by_product WHERE product_id = ?`, id).
		WithContext(ctx).Scan(&p.Available, &p.Reserved, &p.Watermark)
	return p, ignoreMissing(err)
}

func (db *Cassandra) Stock(ctx context.Context, product, zone string) (Stock, error) {
	s := Stock{ProductID: product, ZoneID: zone}
	err := db.session.Query(`SELECT available_quantity, reserved_quantity, order_reserved_quantity
		FROM warehouse.inventory_by_product_zone WHERE product_id = ? AND zone_id = ?`, product, zone).
		WithContext(ctx).Scan(&s.Available, &s.Reserved, &s.OrderReserved)
	return s, ignoreMissing(err)
}

func (db *Cassandra) Order(ctx context.Context, id string) (Order, error) {
	o := Order{ID: id}
	var items string
	err := db.session.Query(`SELECT status, items_json, last_event_at_ns FROM warehouse.orders_by_id
		WHERE order_id = ?`, id).WithContext(ctx).Scan(&o.Status, &items, &o.Watermark)
	if err != nil {
		return o, ignoreMissing(err)
	}
	return o, json.Unmarshal([]byte(items), &o.Items)
}

func ignoreMissing(err error) error {
	if errors.Is(err, gocql.ErrNotFound) {
		return nil
	}
	return err
}

const offsetsPerBucket = 1024

func (db *Cassandra) LoadPlan(ctx context.Context, partition int32, offset int64) (Plan, error) {
	var raw []byte
	err := db.session.Query(`SELECT plan FROM warehouse.event_write_plans
		WHERE partition_id = ? AND offset_bucket = ? AND kafka_offset = ?`,
		partition, offset/offsetsPerBucket, offset).WithContext(ctx).Scan(&raw)
	if err != nil {
		return Plan{}, ignoreMissing(err)
	}
	var plan Plan
	err = json.Unmarshal(raw, &plan)
	return plan, err
}

func (db *Cassandra) SavePlan(ctx context.Context, partition int32, offset int64, plan Plan) (Plan, error) {
	raw, err := json.Marshal(plan)
	if err != nil {
		return Plan{}, err
	}
	previous := make(map[string]any)
	applied, err := db.session.Query(`INSERT INTO warehouse.event_write_plans
		(partition_id, offset_bucket, kafka_offset, plan) VALUES (?, ?, ?, ?) IF NOT EXISTS`,
		partition, offset/offsetsPerBucket, offset, raw).WithContext(ctx).MapScanCAS(previous)
	if err != nil {
		return Plan{}, fmt.Errorf("%w: save plan: %w", ErrWrite, err)
	}
	if applied {
		return plan, nil
	}
	raw, ok := previous["plan"].([]byte)
	if !ok {
		return Plan{}, fmt.Errorf("plan missing from Cassandra CAS response")
	}
	var saved Plan
	err = json.Unmarshal(raw, &saved)
	return saved, err
}

func (db *Cassandra) Apply(ctx context.Context, e Event, version int, partition int32, offset int64, plan Plan) error {
	const timestampBase = 1_700_000_000_000_000
	batch := db.session.NewBatch(gocql.LoggedBatch).WithContext(ctx).WithTimestamp(timestampBase + offset)
	zones := make(map[string]bool)
	for _, s := range plan.Stocks {
		if !zones[s.ZoneID] {
			batch.Query(`INSERT INTO warehouse.zones_by_id (zone_id) VALUES (?)`, s.ZoneID)
			zones[s.ZoneID] = true
		}
		batch.Query(`INSERT INTO warehouse.inventory_by_product_zone
			(product_id, zone_id, available_quantity, reserved_quantity, order_reserved_quantity)
			VALUES (?, ?, ?, ?, ?)`, s.ProductID, s.ZoneID, s.Available, s.Reserved, s.OrderReserved)
		batch.Query(`INSERT INTO warehouse.inventory_by_zone
			(zone_id, product_id, available_quantity, reserved_quantity) VALUES (?, ?, ?, ?)`,
			s.ZoneID, s.ProductID, s.Available, s.Reserved)
	}
	for _, p := range plan.Products {
		batch.Query(`INSERT INTO warehouse.inventory_by_product
			(product_id, total_available, total_reserved, last_event_at_ns) VALUES (?, ?, ?, ?)`,
			p.ID, p.Available, p.Reserved, p.Watermark)
	}
	if o := plan.Order; o != nil {
		items, err := json.Marshal(o.Items)
		if err != nil {
			return err
		}
		batch.Query(`INSERT INTO warehouse.orders_by_id (order_id, status, items_json, last_event_at_ns)
			VALUES (?, ?, ?, ?)`, o.ID, o.Status, string(items), o.Watermark)
	}
	at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil {
		return err
	}
	batch.Query(`INSERT INTO warehouse.processed_events (event_id, event_type, outcome, occurred_at,
		schema_version, partition_id, kafka_offset, supplier_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.Type, plan.Outcome, at, version, partition, offset, e.SupplierID)
	if err := db.session.ExecuteBatch(batch); err != nil {
		return fmt.Errorf("%w: logged batch: %w", ErrWrite, err)
	}
	return nil
}
