#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
run="$(date +%s)-$$"
consumer_stopped=0
node_stopped=0
cleanup() {
  if (( node_stopped )); then docker compose start cassandra-2; fi
  if (( consumer_stopped )); then docker compose start consumer; fi
}
trap cleanup EXIT

wait_for() {
  local description=$1
  shift
  local deadline=$((SECONDS + 120))
  until "$@"; do
    if (( SECONDS >= deadline )); then
      printf 'Не пройдена проверка: %s\n' "$description" >&2
      return 1
    fi
    sleep 2
  done
  printf 'OK  %s\n' "$description"
}

send() {
  local version=$1 id=$2 type=$3 fields=$4
  jq -nc --arg id "$run-$id" --arg kind "$type" --argjson fields "$fields" \
    '{event_id: $id, event_type: $kind} + $fields' |
    curl -fsS --max-time 20 -H 'Content-Type: application/json' --data-binary @- \
      "http://localhost:8086/events?version=$version" >/dev/null
}

product_event() {
  local id=$1 type=$2 sku=$3 quantity=$4 timestamp=${5:-}
  local fields
  fields=$(jq -nc --arg product "$run-$sku" --argjson quantity "$quantity" --arg timestamp "$timestamp" \
    '{product_id: $product, zone_id: "ZONE-A", quantity: $quantity}
      + (if $timestamp == "" then {} else {timestamp: $timestamp} end)')
  send 1 "$id" "$type" "$fields"
}

cql() {
  docker compose exec -T cassandra-1 cqlsh -e "CONSISTENCY QUORUM; $1"
}

has_row() {
  local query=$1 expected=$2 result
  result=$(cql "$query" 2>/dev/null) || return 1
  awk -F'|' -v expected="$expected" '
    {
      values = ""
      for (i = 1; i <= NF; i++) {
        value = $i
        gsub(/^[[:space:]]+|[[:space:]]+$/, "", value)
        values = values (i == 1 ? "" : "|") value
      }
      if (values == expected) found = 1
    }
    END { exit !found }
  ' <<<"$result"
}

product_totals() {
  has_row "SELECT total_available, total_reserved FROM warehouse.inventory_by_product WHERE product_id='$run-$1';" "$2"
}

zone_stock() {
  has_row "SELECT available_quantity, reserved_quantity FROM warehouse.inventory_by_product_zone WHERE product_id='$run-$1' AND zone_id='$2';" "$3"
}

event_outcome() {
  has_row "SELECT outcome FROM warehouse.processed_events WHERE event_id='$run-$1';" "$2"
}

healthy() {
  curl -fsS --max-time 6 http://localhost:8087/health >/dev/null
}

nodes_up() {
  local status
  status=$(docker compose exec -T cassandra-1 nodetool status 2>/dev/null) || return 1
  [[ $(awk '/^UN[[:space:]]/ {n++} END {print n+0}' <<<"$status") == "$1" ]]
}

prom_query() {
  curl -fsSG --data-urlencode "query=$1" http://localhost:9090/api/v1/query |
    jq -e '.data.result | length > 0' >/dev/null
}

wait_for 'consumer /health' healthy
wait_for 'три узла Cassandra в состоянии UN' nodes_up 3
wait_for 'справочная вместимость демонстрационной зоны' has_row "SELECT capacity FROM warehouse.zones_by_id WHERE zone_id='ZONE-A';" 1000

product_event receive PRODUCT_RECEIVED basic 100
wait_for 'приёмка в зоне' zone_stock basic ZONE-A '100|0'
wait_for 'итог после приёмки' product_totals basic '100|0'
product_event reserve PRODUCT_RESERVED basic 30
wait_for 'резервирование' zone_stock basic ZONE-A '70|30'
send 1 move PRODUCT_MOVED "{\"product_id\":\"$run-basic\",\"from_zone_id\":\"ZONE-A\",\"to_zone_id\":\"ZONE-B\",\"quantity\":20}"
wait_for 'остаток в исходной зоне' zone_stock basic ZONE-A '50|30'
wait_for 'остаток в целевой зоне' zone_stock basic ZONE-B '20|0'
product_event ship PRODUCT_SHIPPED basic 10
wait_for 'отгрузка' zone_stock basic ZONE-A '40|30'
send 1 order-created ORDER_CREATED "{\"order_id\":\"$run-order\",\"items\":[{\"product_id\":\"$run-basic\",\"zone_id\":\"ZONE-A\",\"quantity\":15}]}"
wait_for 'создание заказа резервирует товар' zone_stock basic ZONE-A '25|45'
send 1 order-completed ORDER_COMPLETED "{\"order_id\":\"$run-order\"}"
wait_for 'завершение заказа списывает резерв' zone_stock basic ZONE-A '25|30'
wait_for 'статус заказа COMPLETED' has_row "SELECT status FROM warehouse.orders_by_id WHERE order_id='$run-order';" COMPLETED
product_event release PRODUCT_RELEASED basic 5
product_event count INVENTORY_COUNTED basic 42
wait_for 'снятие резерва и пересчёт' zone_stock basic ZONE-A '42|25'

product_event duplicate PRODUCT_RECEIVED duplicate 50
product_event duplicate PRODUCT_RECEIVED duplicate 50
product_event mirror PRODUCT_RECEIVED mirror 100
wait_for 'запись после дубля обработана' event_outcome mirror applied
wait_for 'дубль учтён один раз' zone_stock duplicate ZONE-A '50|0'
wait_for 'согласованный остаток в inventory_by_product_zone' zone_stock mirror ZONE-A '100|0'
wait_for 'согласованный итог в inventory_by_product' product_totals mirror '100|0'
wait_for 'согласованный остаток в inventory_by_zone' has_row "SELECT available_quantity, reserved_quantity FROM warehouse.inventory_by_zone WHERE zone_id='ZONE-A' AND product_id='$run-mirror';" '100|0'

product_event ordered-receive PRODUCT_RECEIVED ordered 100 '2026-04-01T12:00:00Z'
product_event ordered-ship PRODUCT_SHIPPED ordered 20 '2026-04-01T12:05:00Z'
product_event stale PRODUCT_RECEIVED ordered 50 '2026-04-01T12:02:00Z'
wait_for 'опоздавшее событие помечено stale' event_outcome stale stale
wait_for 'опоздавшее событие не меняет остаток' product_totals ordered '80|0'

product_event invalid PRODUCT_SHIPPED invalid -5
product_event after-dlq PRODUCT_RECEIVED recovery 7
wait_for 'consumer продолжает обработку после невалидного события' event_outcome after-dlq applied
{
  docker compose exec -T kafka kafka-console-consumer --bootstrap-server kafka:9092 \
    --topic warehouse-events-dlq --from-beginning --timeout-ms 6000 2>/dev/null || true
} | jq -se --arg id "$run-invalid" \
  'any(.[]; .original_event.event_id == $id and .original_event.quantity == -5
            and .error_code == "VALIDATION_ERROR" and .kafka_metadata.offset >= 0
            and .failed_at != null and .original_value_base64 != null)' >/dev/null
printf 'OK  DLQ содержит событие, причину и метаданные\n'

product_event cluster-receive PRODUCT_RECEIVED cluster 200
wait_for 'остаток перед остановкой узла' product_totals cluster '200|0'
docker compose stop cassandra-2
node_stopped=1
wait_for 'два узла Cassandra в состоянии UN' nodes_up 2
product_event cluster-ship PRODUCT_SHIPPED cluster 50
wait_for 'запись с двумя узлами при QUORUM' product_totals cluster '150|0'
wait_for 'consumer остаётся готов при потере одного узла' healthy
for level in ONE QUORUM ALL; do
  result=$(docker compose exec -T cassandra-1 cqlsh -e "CONSISTENCY $level; SELECT total_available FROM warehouse.inventory_by_product WHERE product_id='$run-cluster';" 2>&1 || true)
  if [[ $level == ALL ]]; then
    [[ $result == *Unavailable* ]]
  else
    [[ $result == *150* ]]
  fi
  printf 'OK  CL=%s при двух узлах\n' "$level"
done
docker compose start cassandra-2
node_stopped=0
wait_for 'возврат третьего узла Cassandra' nodes_up 3

product_event schema-v1 PRODUCT_RECEIVED schema 2
send 2 schema-v2 PRODUCT_RECEIVED "{\"product_id\":\"$run-schema\",\"zone_id\":\"ZONE-B\",\"quantity\":3,\"supplier_id\":\"SUP-001\"}"
wait_for 'обе версии события применены' product_totals schema '5|0'
wait_for 'V1 поставщик null' has_row "SELECT schema_version, supplier_id FROM warehouse.processed_events WHERE event_id='$run-schema-v1';" '1|null'
wait_for 'V2 поставщик SUP-001' has_row "SELECT schema_version, supplier_id FROM warehouse.processed_events WHERE event_id='$run-schema-v2';" '2|SUP-001'
curl -fsS http://localhost:8085/subjects/warehouse-events-value/versions | jq -e 'index(1) != null and index(2) != null' >/dev/null
curl -fsS http://localhost:8085/config/warehouse-events-value | jq -e '.compatibilityLevel == "BACKWARD"' >/dev/null
printf 'OK  обе версии в Schema Registry, режим BACKWARD\n'

for metric in consumer_lag events_processed_total event_processing_duration_seconds_bucket cassandra_write_errors_total; do
  wait_for "метрика $metric" prom_query "$metric"
done
curl -fsS -u admin:admin http://localhost:3000/api/dashboards/uid/warehouse-consumer |
  jq -e '.dashboard.panels | length >= 3' >/dev/null
printf 'OK  дашборд Grafana\n'

docker compose stop consumer
consumer_stopped=1
for i in {1..12}; do product_event "lag-$i" PRODUCT_RECEIVED lag 1; done
wait_for 'lag выше порога при остановленном consumer' prom_query 'consumer_lag{job="lag-exporter"} > 10'
wait_for 'алерт в состоянии firing' prom_query 'ALERTS{alertname="WarehouseConsumerLag",alertstate="firing"}'
docker compose start consumer
consumer_stopped=0
wait_for 'consumer готов после перезапуска' healthy
wait_for 'события догнаны с сохранённого offset' product_totals lag '12|0'
wait_for 'lag вернулся к нулю' prom_query 'consumer_lag{job="lag-exporter"} == 0'
