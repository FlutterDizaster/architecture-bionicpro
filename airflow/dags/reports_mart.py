"""Витрина отчётов: клиенты и протезы из CRM + телеметрия за день -> ClickHouse reports.user_prosthesis_daily.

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
MART = "user_prosthesis_daily"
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


def extract_crm(**_):
    rows = PostgresHook(postgres_conn_id="crm_db").get_records("""
        SELECT p.id, p.serial_number, p.model, c.sso_username, c.full_name, c.country
        FROM prostheses p JOIN customers c ON c.id = p.customer_id
    """)
    return {r[0]: {"serial_number": r[1], "model": r[2], "username": r[3], "customer_name": r[4], "country": r[5]}
            for r in rows}


def extract_telemetry(ti, **_):
    period = ti.xcom_pull(task_ids="days_to_process")
    if not period:
        return []
    rows = PostgresHook(postgres_conn_id="telemetry_db").get_records("""
        SELECT prosthesis_id, recorded_at::date AS day,
               sum(movements), avg(avg_response_ms),
               percentile_cont(0.95) WITHIN GROUP (ORDER BY avg_response_ms),
               min(battery_pct), sum(errors)
        FROM telemetry
        WHERE recorded_at >= %s AND recorded_at < %s::date + 1
        GROUP BY prosthesis_id, day
    """, parameters=(period["start"], period["end"]))
    return [[r[0], r[1].isoformat(), int(r[2]), float(r[3]), float(r[4]), int(r[5]), int(r[6])] for r in rows]


def load_mart(ti, **_):
    period = ti.xcom_pull(task_ids="days_to_process")
    if not period:
        print("новых закрытых дней нет")
        return
    crm = {int(k): v for k, v in ti.xcom_pull(task_ids="extract_crm").items()}
    telemetry = ti.xcom_pull(task_ids="extract_telemetry")

    lines = []
    for pid, day, movements, avg_ms, p95_ms, min_battery, errors in telemetry:
        p = crm.get(pid)
        if p is None:  # протеза нет в CRM: в отчёт пользователю его не привязать
            continue
        lines.append(json.dumps({
            "username": p["username"], "customer_name": p["customer_name"], "country": p["country"],
            "prosthesis_id": pid, "serial_number": p["serial_number"], "model": p["model"], "day": day,
            "movements": movements, "avg_response_ms": avg_ms, "p95_response_ms": p95_ms,
            "min_battery_pct": min_battery, "errors": errors,
        }, ensure_ascii=False))
    if lines:
        ch("INSERT INTO reports.user_prosthesis_daily FORMAT JSONEachRow", "\n".join(lines).encode())
    ch(f"INSERT INTO reports.etl_progress (mart, processed_until) VALUES ('{MART}', '{period['end']}')")
    print(f"витрина: {len(lines)} строк за {period['start']}..{period['end']}")


with DAG(
    dag_id="reports_mart",
    start_date=datetime(2026, 12, 1),
    schedule="0 1 * * *",  # раз в сутки, после закрытия дня
    catchup=False,
    max_active_runs=1,
    tags=["reports"],
) as dag:
    period = PythonOperator(task_id="days_to_process", python_callable=days_to_process)
    crm = PythonOperator(task_id="extract_crm", python_callable=extract_crm)
    telemetry = PythonOperator(task_id="extract_telemetry", python_callable=extract_telemetry)
    load = PythonOperator(task_id="load_mart", python_callable=load_mart)

    period >> [crm, telemetry] >> load
