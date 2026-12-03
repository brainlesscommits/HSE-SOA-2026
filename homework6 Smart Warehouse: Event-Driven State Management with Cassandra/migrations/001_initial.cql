CREATE KEYSPACE IF NOT EXISTS warehouse
WITH replication = {'class': 'NetworkTopologyStrategy', 'dc1': 3};

CREATE TABLE IF NOT EXISTS warehouse.inventory_by_product_zone (
    product_id text,
    zone_id text,
    available_quantity bigint,
    reserved_quantity bigint,
    order_reserved_quantity bigint,
    PRIMARY KEY (product_id, zone_id)
);

CREATE TABLE IF NOT EXISTS warehouse.inventory_by_product (
    product_id text PRIMARY KEY,
    total_available bigint,
    total_reserved bigint,
    last_event_at_ns bigint
);

CREATE TABLE IF NOT EXISTS warehouse.inventory_by_zone (
    zone_id text,
    product_id text,
    available_quantity bigint,
    reserved_quantity bigint,
    PRIMARY KEY (zone_id, product_id)
);

CREATE TABLE IF NOT EXISTS warehouse.orders_by_id (
    order_id text PRIMARY KEY,
    status text,
    items_json text,
    last_event_at_ns bigint
);

CREATE TABLE IF NOT EXISTS warehouse.processed_events (
    event_id text PRIMARY KEY,
    event_type text,
    outcome text,
    occurred_at timestamp,
    schema_version int,
    partition_id int,
    kafka_offset bigint
);

CREATE TABLE IF NOT EXISTS warehouse.event_write_plans (
    partition_id int,
    offset_bucket bigint,
    kafka_offset bigint,
    plan blob,
    PRIMARY KEY ((partition_id, offset_bucket), kafka_offset)
);
