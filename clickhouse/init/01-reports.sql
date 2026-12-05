CREATE DATABASE IF NOT EXISTS reports;

-- До какого дня включительно витрина собрана. API не отдаёт отчёт дальше этой даты.
CREATE TABLE IF NOT EXISTS reports.etl_progress
(
    mart            LowCardinality(String),
    processed_until Date,
    loaded_at       DateTime DEFAULT now()
)
ENGINE = ReplacingMergeTree(loaded_at)
ORDER BY mart;
