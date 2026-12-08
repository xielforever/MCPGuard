#!/usr/bin/env bash
set -euo pipefail

: "${KUBECONFIG:?set KUBECONFIG to a kubeconfig with access to the zhiqi namespace}"
: "${ZHIQI_PG_PASSWORD:?set ZHIQI_PG_PASSWORD}"

NAMESPACE="${NAMESPACE:-zhiqi}"
PG_HOST="${ZHIQI_PG_HOST:-infra-core-postgres.infra.svc.cluster.local}"
PG_PORT="${ZHIQI_PG_PORT:-5432}"
PG_DATABASE="${ZHIQI_PG_DATABASE:-zhiqi}"
PG_USER="${ZHIQI_PG_USER:-zhiqi_runtime}"

kubectl --kubeconfig "$KUBECONFIG" --namespace "$NAMESPACE" \
  create secret generic zhiqi-postgres \
  --from-literal=password="$ZHIQI_PG_PASSWORD" \
  --dry-run=client -o yaml |
  kubectl --kubeconfig "$KUBECONFIG" apply -f -

cat <<EOF
已在 ${NAMESPACE} 应用 Secret zhiqi-postgres。

请在 Nacos 发布以下配置：
  Namespace: zhiqi
  Group:     ZHIQI
  Data ID:   metadata-pg.json
  Format:    JSON

$(printf '{\n  "host": "%s",\n  "port": %s,\n  "database": "%s",\n  "username": "%s"\n}' "$PG_HOST" "$PG_PORT" "$PG_DATABASE" "$PG_USER")
EOF
