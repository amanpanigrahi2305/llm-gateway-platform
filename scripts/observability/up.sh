#!/usr/bin/env bash
# Monitoring on the local kind cluster, namespace observability:
#   kube-prometheus-stack (Prometheus, Alertmanager, Grafana, operator),
#   Tempo (traces) and the OpenTelemetry Collector (OTLP in, Tempo out).
# Chart versions are pinned. Grafana's admin password is random and stays in
# the Secret observability/grafana-admin (never printed).
#   scripts/observability/up.sh
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
NS=observability

kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f - >/dev/null
if ! kubectl -n $NS get secret grafana-admin >/dev/null 2>&1; then
  kubectl -n $NS create secret generic grafana-admin --from-literal=admin-user=admin \
    --from-literal=admin-password="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" >/dev/null
  echo "Grafana admin password created (Secret $NS/grafana-admin)"
fi

echo "== kube-prometheus-stack 94.0.0"
helm upgrade --install monitoring kube-prometheus-stack --repo https://prometheus-community.github.io/helm-charts \
  --version 94.0.0 -n $NS -f observability/kube-prometheus-stack.yaml --wait --timeout 10m >/dev/null
echo "== tempo 1.24.4"
helm upgrade --install tempo tempo --repo https://grafana.github.io/helm-charts \
  --version 1.24.4 -n $NS -f observability/tempo.yaml --wait --timeout 5m >/dev/null
echo "== opentelemetry-collector 0.183.2"
helm upgrade --install otel-collector opentelemetry-collector --repo https://open-telemetry.github.io/opentelemetry-helm-charts \
  --version 0.183.2 -n $NS -f observability/otel-collector.yaml --wait --timeout 5m >/dev/null

kubectl -n $NS get pods --no-headers | awk '{print "  " $1, $2, $3}'
echo "Grafana:    kubectl -n $NS port-forward svc/monitoring-grafana 3000:80"
echo "Prometheus: kubectl -n $NS port-forward svc/monitoring-kube-prometheus-prometheus 9090:9090"
