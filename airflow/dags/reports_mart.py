"""Витрина отчётов: дневные агрегаты телеметрии -> ClickHouse reports.telemetry_daily.

Клиентов и протезы из CRM DAG больше не читает: они приходят в ClickHouse через CDC (Debezium -> Kafka),
а витрину reports.user_report_daily собирает MaterializedView на каждую вставку телеметрии.
Берём только закрытые дни (до вчера включительно), начиная с дня после processed_until.
Если прогон упал, следующий доберёт пропущенные дни сам.
"""
import json
import os
from datetime import date, datetime, timedelta

import requests
from airflow import DAG
from airflow.operators.python import PythonOperator
from airflow.providers.postgres.hooks.postgres import PostgresHook

CLICKHOUSE_URL = os.environ.get("CLICKHOUSE_URL", "http://clickhouse:8123")
MART = "user_report_daily"
FIRST_DAY_LAG = 21  # пустая витрина: берём три недели истории


def ch(query, data=None):
    r = requests.post(CLICKHOUSE_URL, params={"query": query}, data=data, timeout=60)
    r.raise_for_status()
    return r.text


def days_to_process(**_):
    last = ch(f"SELECT max(processed_until) FROM reports.etl_progress FINAL WHERE mart = '{MART}'").strip()
    start = (date.fromisoformat(last) + timedelta(days=1)) if last and last != "1970-01-01" \
        else date.today() - timedelta(days=FIRST_DAY_LAG)
    end = date.today() - timedelta(days=1)
    return {"start": start.isoformat(), "end": end.isoformat()} if start <= end else None


def load_telemetry(ti, **_):
    period = ti.xcom_pull(task_ids="days_to_process")
    if not period:
        print("новых закрытых дней нет")
        return
    # витрину собирает MV через JOIN с CDC-копией CRM; пока снимок CRM не доехал, грузить рано,
    # иначе дни уйдут в processed_until без строк в витрине. Падаем, Airflow повторит позже
    for table in ("crm_customers", "crm_prostheses"):
        if int(ch(f"SELECT count() FROM reports.{table}").strip() or 0) == 0:
            raise RuntimeError(f"CDC-копия CRM в ClickHouse ещё пустая: {table}")

    # агрегаты идут из PostgreSQL сразу в ClickHouse, без XCom и метабазы Airflow
    conn = PostgresHook(postgres_conn_id="telemetry_db").get_conn()
    with conn.cursor() as cur:
        cur.execute("""
            SELECT prosthesis_id, recorded_at::date AS day,
                   sum(movements), avg(avg_response_ms),
                   percentile_cont(0.95) WITHIN GROUP (ORDER BY avg_response_ms),
                   min(battery_pct), sum(errors)
            FROM telemetry
            WHERE recorded_at >= %s AND recorded_at < %s::date + 1
            GROUP BY prosthesis_id, day
        """, (period["start"], period["end"]))
        total = 0
        while rows := cur.fetchmany(10000):
            lines = [json.dumps({"prosthesis_id": r[0], "day": r[1].isoformat(), "movements": int(r[2]),
                                 "avg_response_ms": float(r[3]), "p95_response_ms": float(r[4]),
                                 "min_battery_pct": int(r[5]), "errors": int(r[6])}) for r in rows]
            # вставка в telemetry_daily запускает MaterializedView, он дописывает витрину user_report_daily
            ch("INSERT INTO reports.telemetry_daily FORMAT JSONEachRow", "\n".join(lines).encode())
            total += len(lines)
    conn.close()
    ch(f"INSERT INTO reports.etl_progress (mart, processed_until) VALUES ('{MART}', '{period['end']}')")
    print(f"телеметрия: {total} строк за {period['start']}..{period['end']}")


with DAG(
    dag_id="reports_mart",
    start_date=datetime(2026, 12, 1),
    schedule="0 1 * * *",  # раз в сутки, после закрытия дня
    catchup=False,
    max_active_runs=1,
    default_args={"retries": 5, "retry_delay": timedelta(minutes=1)},
    tags=["reports"],
) as dag:
    period = PythonOperator(task_id="days_to_process", python_callable=days_to_process)
    load = PythonOperator(task_id="load_telemetry", python_callable=load_telemetry)

    period >> load
