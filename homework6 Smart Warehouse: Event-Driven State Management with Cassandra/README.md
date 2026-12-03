## Запуск

```bash
docker compose up -d --build
docker compose ps -a
curl -fsS http://localhost:8087/health
```

При первом старте Cassandra последовательно запускает три узла. Одноразовые сервисы `cassandra-migrate` и `kafka-init` после успешной инициализации переходят в состояние `Exited (0)`. Состояние Cassandra, данные Kafka, offsets и схемы сохраняются в именованных томах.

| Сервис | Адрес |
| --- | --- |
| WMS | `http://localhost:8086/events` |
| Consumer | `http://localhost:8087/health`, `http://localhost:8087/metrics` |
| Kafka | `localhost:19092` |
| Schema Registry | `http://localhost:8085` |
| Prometheus | `http://localhost:9090` |
| Grafana | `http://localhost:3000/d/warehouse-consumer`, вход `admin/admin` |

## События

`POST /events?version=1` выбирает Avro V1. По умолчанию используется V2. WMS генерирует `event_id` и время UTC в RFC3339, если они опущены. HTTP 202 содержит идентификатор, партицию и offset опубликованного события. Проверить результат обработки можно по журналу consumer, по `event_id` в Cassandra или в DLQ.

```bash
curl -fsS 'http://localhost:8086/events?version=2' \
  -H 'Content-Type: application/json' \
  -d '{
    "event_type": "PRODUCT_RECEIVED",
    "product_id": "SKU-001",
    "zone_id": "ZONE-A",
    "quantity": 100,
    "supplier_id": "SUP-001"
  }'

docker compose logs -f consumer
```

Помимо `event_id`, `event_type` и `timestamp`, операции используют следующие поля.

| Событие | Поля и эффект |
| --- | --- |
| `PRODUCT_RECEIVED` | `product_id`, `zone_id`, `quantity`. Добавляет доступный остаток. V2 принимает `supplier_id`. |
| `PRODUCT_SHIPPED` | `product_id`, `zone_id`, `quantity`. Списывает доступный остаток. |
| `PRODUCT_MOVED` | `product_id`, `from_zone_id`, `to_zone_id`, `quantity`. Переносит доступный остаток между зонами. |
| `PRODUCT_RESERVED` | `product_id`, `zone_id`, `quantity`. Переводит доступный товар в резерв. |
| `PRODUCT_RELEASED` | `product_id`, `zone_id`, `quantity`. Возвращает свободную часть резерва в доступный остаток. |
| `INVENTORY_COUNTED` | `product_id`, `zone_id`, `quantity` с фактическим доступным количеством, включая ноль. |
| `ORDER_CREATED` | `order_id`, массив `items` из 1–20 позиций с полями `product_id`, `zone_id`, `quantity`. Резервирует каждую позицию и сохраняет заказ со статусом `CREATED`. |
| `ORDER_COMPLETED` | `order_id`. Списывает зарезервированные позиции и ставит статус `COMPLETED`. |

В `product_id` передаётся SKU, а `zone_id` идентифицирует место хранения. Для заказа потребитель проверяет все позиции перед записью. Резерв заказа защищён от обычного снятия резерва. Некорректное количество, недостаточный остаток или недопустимое состояние заказа приводят к отправке записи в DLQ.

## Модель Cassandra

| Таблица | Partition key | Clustering key | Запрос |
| --- | --- | --- | --- |
| `inventory_by_product_zone` | `product_id` | `zone_id` | Остаток SKU в одной зоне или разбивка по всем зонам SKU |
| `inventory_by_product` | `product_id` | — | Общие доступный и зарезервированный остатки и время последнего события SKU |
| `inventory_by_zone` | `zone_id` | `product_id` | Все SKU зоны или точечный остаток в зоне |
| `zones_by_id` | `zone_id` | — | Паспорт зоны и справочная вместимость по ID |
| `orders_by_id` | `order_id` | — | Статус и позиции заказа по ID |
| `processed_events` | `event_id` | — | Проверка дубликата, результат обработки, offset и поставщик приёмки |
| `event_write_plans` | `(partition_id, offset_bucket)` | `kafka_offset` | Восстановление подготовленной записи по offset. Бакет ограничен 1024 значениями offset. |

Миграция 003 задаёт вместимость 1000 единиц для демонстрационных `ZONE-A` и `ZONE-B`. При первом обновлении остатков в другой зоне появляется запись с её идентификатором. Вместимость задаётся отдельно и используется как справочный атрибут.

Примеры прямых запросов:

```bash
docker compose exec cassandra-1 cqlsh
```

```sql
CONSISTENCY QUORUM;
SELECT * FROM warehouse.inventory_by_product_zone
WHERE product_id = 'SKU-001' AND zone_id = 'ZONE-A';
SELECT * FROM warehouse.inventory_by_product_zone WHERE product_id = 'SKU-001';
SELECT * FROM warehouse.inventory_by_product WHERE product_id = 'SKU-001';
SELECT * FROM warehouse.inventory_by_zone WHERE zone_id = 'ZONE-A';
SELECT capacity FROM warehouse.zones_by_id WHERE zone_id = 'ZONE-A';
```

## Гарантии обработки

- В `warehouse-events` выделена одна партиция. Kafka group `warehouse-state-consumer` обрабатывает записи последовательно, включая заказы с несколькими SKU и перемещения между зонами. Увеличение числа партиций потребует пересмотра модели упорядочивания. Сохранённые Cassandra offset и Kafka topic образуют одну историю. При сбросе Kafka до пустого состояния требуется также сбросить соответствующее состояние Cassandra.
- Перед применением нового события consumer проверяет `event_id` и время последнего события для всех затронутых SKU и заказа. Если хотя бы одна отметка времени новее или равна входной, всё событие получает результат `stale`. Дубликат пропускается даже при новом offset.
- Consumer сохраняет абсолютные значения для offset через `INSERT … IF NOT EXISTS` с уровнем `SERIAL` для Paxos и `QUORUM` для записи. Затем один Cassandra logged batch записывает новые остатки, агрегаты, заказ и отметку о событии. При повторе после таймаута или рестарта consumer использует сохранённый план, поэтому изменения количества не складываются повторно. Временная метка записи Cassandra монотонно растёт с offset и защищает новые строки от запоздавшего повторения старого batch.
- Cassandra batchlog обеспечивает завершение изменений между партициями после частичного сбоя. Cassandra изолирует чтения внутри одной партиции. Независимые чтения разных таблиц во время применения или восстановления batch могут увидеть разные стадии выполнения. Consumer переходит к следующей записи после подтверждения batch на `QUORUM`. [Семантика BATCH в Cassandra](https://cassandra.apache.org/doc/latest/cassandra/developing/cql/cql_singlefile.html)
- Offset коммитится после подтверждённой записи, пропуска дубликата или подтверждённой публикации в `warehouse-events-dlq`. DLQ содержит декодированное событие, исходные Avro-байты в base64, причину, код, время и Kafka-метаданные. Ошибки формата отправляются с исходными байтами. Ключ DLQ содержит исходные topic, partition и offset, чтобы идентифицировать повторную публикацию.
- При временной недоступности инфраструктуры consumer повторяет операцию. Если за 45 секунд обработка не завершилась, контейнер перезапускается и Kafka повторно доставляет запись. В стенде планы и ID обработанных событий хранятся бессрочно, чтобы повторное чтение старых offset оставалось идемпотентным.

Для `warehouse` используется `NetworkTopologyStrategy`, в `dc1` три реплики. Запись и чтение идут с `QUORUM`. Пересечение кворумов позволяет читать подтверждённый результат предыдущей записи при расчёте нового остатка. `ONE` требует одну реплику и может ответить быстрее или при двух отказах, но может вернуть более старое значение. `ALL` требует три доступные реплики. Kafka в стенде развёрнута на одном брокере.

## Мониторинг

`/health` проверяет доступность Kafka и чтение Cassandra на `QUORUM`, при ошибке отвечает HTTP 503. В Grafana есть lag по партициям, throughput по типам и частота ошибок записи Cassandra. Histogram `event_processing_duration_seconds` измеряет время от начала обработки записи до commit, включая повторные попытки.

`consumer_lag` равен разнице между конечным и закоммиченным offset. До первого commit используется начало доступного Kafka-лога. Отдельный `lag-exporter` опрашивает Kafka, когда consumer остановлен. В Prometheus правило `WarehouseConsumerLag` переходит в `firing`, если lag превышает 10 записей в течение 15 секунд.

## Эволюция схемы

Схемы лежат в `internal/eventwire/schemas` и регистрируются в одном subject `warehouse-events-value`. Для subject выставлен режим `BACKWARD`. V2 добавляет поле `supplier_id` с типом `["null", "string"]` и `default: null`, поэтому новое поле имеет значение по умолчанию при чтении V1. Consumer определяет writer schema по ID в Confluent-заголовке Avro и распознаёт обе версии в одном потоке. Миграция 002 добавляет `supplier_id` в журнал событий. V1 сохраняется с CQL `null`, V2 сохраняет переданный идентификатор.

```bash
curl -fsS http://localhost:8085/config/warehouse-events-value
curl -fsS http://localhost:8085/subjects/warehouse-events-value/versions
```

Чтобы добавить следующую версию:

1. Скопируйте последнюю схему в файл новой версии, сохранив имя, namespace и прежние поля. Совместимое дополнительное поле снабдите значением по умолчанию.
2. Выполните проверку Registry, например для V3:

   ```bash
   jq -Rs '{schema: ., schemaType: "AVRO"}' \
     internal/eventwire/schemas/warehouse-event-v3.avsc |
     curl -fsS -H 'Content-Type: application/vnd.schemaregistry.v1+json' \
       --data-binary @- \
       'http://localhost:8085/compatibility/subjects/warehouse-events-value/versions/latest?verbose=true'
   ```

3. При необходимости добавьте CQL-миграцию, обновите структуру Go и выбор версии в WMS и consumer. Добавьте новую версию в список регистрации, сохранив поддержку старых ID.
4. Пересоберите и запустите стенд. Проверьте прежние и новые сообщения в одном топике и проверьте значения нового поля в Cassandra.

## Проверка

```bash
go test ./...
bash scripts/demo.sh
```