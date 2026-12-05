-- reports-api только читает витрину и прогресс ETL, писать ему нечего
CREATE USER IF NOT EXISTS reports_api IDENTIFIED WITH sha256_password BY 'reports-api-dev';
GRANT SELECT ON reports.user_report_daily TO reports_api;
GRANT SELECT ON reports.etl_progress TO reports_api;
