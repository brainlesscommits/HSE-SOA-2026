CREATE TABLE IF NOT EXISTS warehouse.zones_by_id (
    zone_id text PRIMARY KEY,
    capacity bigint
);

INSERT INTO warehouse.zones_by_id (zone_id, capacity) VALUES ('ZONE-A', 1000) IF NOT EXISTS;
INSERT INTO warehouse.zones_by_id (zone_id, capacity) VALUES ('ZONE-B', 1000) IF NOT EXISTS;
