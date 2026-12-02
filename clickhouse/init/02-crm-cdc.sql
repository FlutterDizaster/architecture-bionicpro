-- CRM приходит в ClickHouse через CDC: Debezium -> Kafka (crm.public.*) -> KafkaEngine -> MaterializedView.
-- Debezium с ExtractNewRecordState отдаёт плоскую строку плюс __op, __lsn и __deleted.
-- Email клиента Debezium не передаёт (column.exclude.list): отчётам он не нужен.
-- Текущее состояние держит ReplacingMergeTree: версия = LSN, удалённые строки отсекает FINAL.

CREATE TABLE reports.crm_customers_queue
(
    id           UInt32,
    sso_username String,
    full_name    String,
    country      String,
    created_at   String,
    __op         String,
    __lsn        UInt64,
    __deleted    String
)
ENGINE = Kafka
SETTINGS kafka_broker_list = 'kafka:9092',
         kafka_topic_list = 'crm.public.customers',
         kafka_group_name = 'clickhouse-crm-customers',
         kafka_format = 'JSONEachRow';

CREATE TABLE reports.crm_customers
(
    id           UInt32,
    sso_username String,
    full_name    String,
    country      LowCardinality(String),
    created_at   DateTime64(6, 'UTC'),
    version      UInt64,
    is_deleted   UInt8
)
ENGINE = ReplacingMergeTree(version, is_deleted)
ORDER BY id;

CREATE MATERIALIZED VIEW reports.crm_customers_mv TO reports.crm_customers AS
SELECT id, sso_username, full_name, country,
       parseDateTime64BestEffortOrZero(created_at, 6, 'UTC') AS created_at,
       __lsn AS version,
       __deleted = 'true' AS is_deleted
FROM reports.crm_customers_queue;

CREATE TABLE reports.crm_prostheses_queue
(
    id            UInt32,
    customer_id   UInt32,
    serial_number String,
    model         String,
    installed_at  Int32,  -- Debezium передаёт DATE числом дней от 1970-01-01
    __op          String,
    __lsn         UInt64,
    __deleted     String
)
ENGINE = Kafka
SETTINGS kafka_broker_list = 'kafka:9092',
         kafka_topic_list = 'crm.public.prostheses',
         kafka_group_name = 'clickhouse-crm-prostheses',
         kafka_format = 'JSONEachRow';

CREATE TABLE reports.crm_prostheses
(
    id            UInt32,
    customer_id   UInt32,
    serial_number String,
    model         LowCardinality(String),
    installed_at  Date,
    version       UInt64,
    is_deleted    UInt8
)
ENGINE = ReplacingMergeTree(version, is_deleted)
ORDER BY id;

CREATE MATERIALIZED VIEW reports.crm_prostheses_mv TO reports.crm_prostheses AS
SELECT id, customer_id, serial_number, model,
       addDays(toDate('1970-01-01'), installed_at) AS installed_at,
       __lsn AS version,
       __deleted = 'true' AS is_deleted
FROM reports.crm_prostheses_queue;

-- Дневные агрегаты телеметрии по протезам: их раз в сутки грузит Airflow из базы телеметрии
CREATE TABLE reports.telemetry_daily
(
    prosthesis_id   UInt32,
    day             Date,
    movements       UInt32,
    avg_response_ms Float32,
    p95_response_ms Float32,
    min_battery_pct UInt8,
    errors          UInt32,
    loaded_at       DateTime DEFAULT now()
)
ENGINE = ReplacingMergeTree(loaded_at)
PARTITION BY toYYYYMM(day)
ORDER BY (prosthesis_id, day);

-- Витрина для API: телеметрия за день вместе с клиентом и протезом из CRM.
-- Одна строка на протез пользователя за день, ключ начинается с username: отчёт читается узким диапазоном.
CREATE TABLE reports.user_report_daily
(
    username         String,
    customer_name    String,
    country          LowCardinality(String),
    prosthesis_id    UInt32,
    serial_number    String,
    model            LowCardinality(String),
    day              Date,
    movements        UInt32,
    avg_response_ms  Float32,
    p95_response_ms  Float32,
    min_battery_pct  UInt8,
    errors           UInt32,
    loaded_at        DateTime DEFAULT now()
)
ENGINE = ReplacingMergeTree(loaded_at)
PARTITION BY toYYYYMM(day)
ORDER BY (username, day, prosthesis_id);

-- MaterializedView срабатывает на каждую вставку в telemetry_daily и дописывает строки в витрину.
-- CRM берётся в текущем состоянии на момент вставки; Airflow грузит телеметрию раз в сутки,
-- а CDC доносит изменения CRM за секунды, так что к загрузке клиенты уже на месте.
-- Текущую версию берём через argMax по LSN: FINAL в подзапросе JOIN внутри MV отдавал старые версии строк.
CREATE MATERIALIZED VIEW reports.user_report_daily_mv TO reports.user_report_daily AS
SELECT c.sso_username AS username,
       c.full_name    AS customer_name,
       c.country      AS country,
       t.prosthesis_id,
       p.serial_number,
       p.model,
       t.day,
       t.movements,
       t.avg_response_ms,
       t.p95_response_ms,
       t.min_battery_pct,
       t.errors
FROM reports.telemetry_daily AS t
INNER JOIN
(
    SELECT id, argMax(customer_id, version) AS customer_id, argMax(serial_number, version) AS serial_number,
           argMax(model, version) AS model
    FROM reports.crm_prostheses GROUP BY id HAVING argMax(is_deleted, version) = 0
) AS p ON p.id = t.prosthesis_id
INNER JOIN
(
    SELECT id, argMax(sso_username, version) AS sso_username, argMax(full_name, version) AS full_name,
           argMax(country, version) AS country
    FROM reports.crm_customers GROUP BY id HAVING argMax(is_deleted, version) = 0
) AS c ON c.id = p.customer_id;
