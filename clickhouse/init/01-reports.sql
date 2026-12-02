CREATE DATABASE IF NOT EXISTS reports;

-- Витрина для сервиса отчётов: одна строка на протез пользователя за день.
-- Ключ сортировки начинается с username, поэтому отчёт одного пользователя читается узким диапазоном.
-- ReplacingMergeTree: повторный прогон DAG за тот же день заменяет строки, а не дублирует.
CREATE TABLE IF NOT EXISTS reports.user_prosthesis_daily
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

-- До какого дня включительно Airflow уже собрал витрину. API не отдаёт отчёт дальше этой даты.
CREATE TABLE IF NOT EXISTS reports.etl_progress
(
    mart            LowCardinality(String),
    processed_until Date,
    loaded_at       DateTime DEFAULT now()
)
ENGINE = ReplacingMergeTree(loaded_at)
ORDER BY mart;
