#!/bin/sh
# Регистрирует (или обновляет) коннектор CRM в Kafka Connect. PUT идемпотентен, повторный запуск безопасен.
set -e
CONNECT=${CONNECT_URL:-http://kafka-connect:8083}
until curl -sf "$CONNECT/connectors" >/dev/null; do echo "жду Kafka Connect"; sleep 3; done
curl -sf -X PUT -H "Content-Type: application/json" --data @/debezium/crm-connector.json "$CONNECT/connectors/crm/config"
echo
curl -s "$CONNECT/connectors/crm/status"
echo
