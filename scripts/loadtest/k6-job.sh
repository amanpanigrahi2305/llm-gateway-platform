#!/usr/bin/env bash
# Runs a k6 script from loadtest/ as a Job inside the cluster and prints its
# output. Inside the cluster the load goes pod to pod, not through the host's
# port mapping (which would limit the request rate and add its own latency).
#
#   scripts/loadtest/k6-job.sh NAMESPACE SCRIPT [k6 run options...]
#   scripts/loadtest/k6-job.sh perf capacity.js -e RATE=800 -e GATEWAY_URL=http://llm-gateway
#
# The Job and its ConfigMap are deleted at the end. Exit status: k6's.
set -euo pipefail
cd "$(dirname "$0")/../.." || exit 1
[ $# -ge 2 ] || { sed -n '2,9p' "$0"; exit 2; }
ns=$1 script=$2
shift 2
K6_IMAGE=${K6_IMAGE:-grafana/k6:2.4.0@sha256:d41bb79cd8de5a7ad619b53570e3712633e8bff0937010a5c6c57a4747e7a276}
name="k6-$(date +%s)-$RANDOM"

kubectl -n "$ns" create configmap "$name" --from-file=loadtest/ >/dev/null
trap 'kubectl -n "$ns" delete job "$name" --ignore-not-found --wait=false >/dev/null;
      kubectl -n "$ns" delete configmap "$name" --ignore-not-found >/dev/null' EXIT

# The arguments as a JSON list, so values with spaces or quotes stay intact.
args=$(python3 -c 'import json, sys; print(json.dumps(sys.argv[1:]))' run -q "/scripts/$script" "$@")

kubectl -n "$ns" apply -f - >/dev/null <<EOF
apiVersion: batch/v1
kind: Job
metadata:
  name: $name
  labels: {app.kubernetes.io/name: k6}
spec:
  backoffLimit: 0
  template:
    metadata:
      labels: {app.kubernetes.io/name: k6}
    spec:
      restartPolicy: Never
      securityContext:
        runAsNonRoot: true
        runAsUser: 12345
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: k6
          image: $K6_IMAGE
          args: $args
          resources:
            requests: {cpu: "1", memory: 256Mi}
            limits: {cpu: "4", memory: 2Gi}
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: {drop: [ALL]}
          volumeMounts:
            - {name: scripts, mountPath: /scripts, readOnly: true}
            - {name: tmp, mountPath: /tmp}
      volumes:
        - name: scripts
          configMap: {name: $name}
        - name: tmp
          emptyDir: {}
EOF

# Wait for the end, then print the log.
while :; do
  read -r ok failed <<<"$(kubectl -n "$ns" get job "$name" -o jsonpath='{.status.succeeded} {.status.failed}')"
  [ -n "${ok:-}" ] || [ -n "${failed:-}" ] && break
  sleep 2
done
kubectl -n "$ns" logs "job/$name"
[ -n "${ok:-}" ]
