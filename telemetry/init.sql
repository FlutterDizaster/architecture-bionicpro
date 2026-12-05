-- База телеметрии: то, что чип протеза присылает через API. Для стенда заполняем последние 21 день
CREATE TABLE telemetry (
    id               bigserial PRIMARY KEY,
    prosthesis_id    int NOT NULL,
    recorded_at      timestamptz NOT NULL,
    movements        int NOT NULL,
    avg_response_ms  int NOT NULL,
    battery_pct      smallint NOT NULL,
    errors           int NOT NULL
);
CREATE INDEX ON telemetry (recorded_at);

INSERT INTO telemetry (prosthesis_id, recorded_at, movements, avg_response_ms, battery_pct, errors)
SELECT p, ts,
       (random() * 120)::int,
       60 + (random() * 50)::int,
       100 - (extract(hour FROM ts)::int * 4) % 100,
       CASE WHEN random() < 0.03 THEN 1 ELSE 0 END
FROM generate_series(1, 6) AS p,
     generate_series(date_trunc('day', now()) - interval '21 days', now(), interval '15 minutes') AS ts;
