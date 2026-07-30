#!/usr/bin/env bash
# Run the end-to-end suite against the platform deployed by the Helm chart.
#
# Unlike the Compose suite this exercises the Kubernetes runtime: Agent
# Sessions run as Pods, and the Control Plane is the in-cluster Service they
# dial. Requires kubectl, helm, and a cluster; kind is assumed for image
# loading and can be skipped with KIND_CLUSTER="".
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
NAMESPACE="${NAMESPACE:-agent-platform}"
RELEASE="${RELEASE:-agent-platform}"
KIND_CLUSTER="${KIND_CLUSTER-agent-platform}"
LOCAL_PORT="${LOCAL_PORT:-18080}"
TAG="${TAG:-0.2.0}"

# Docker-only by nature: these restart Compose services or detach container
# networks. Everything else runs unchanged.
FLOWS="${FLOWS:-seed session_flow mcp_flow mcp_sse_flow mcp_stdio_flow management_flow runtime_policy_flow}"

cd "$REPO_ROOT"

echo "==> Building images"
docker compose --profile sample --profile e2e-images build \
  control-plane runtime-worker web research-report-agent stdio-mcp-server

for component in control-plane runtime-worker web; do
  docker tag "multiplayer-agent-platform-${component}:latest" \
             "multiplayer-agent-platform-${component}:${TAG}"
done

if [ -n "$KIND_CLUSTER" ]; then
  echo "==> Loading images into kind/${KIND_CLUSTER}"
  kind load docker-image --name "$KIND_CLUSTER" \
    "multiplayer-agent-platform-control-plane:${TAG}" \
    "multiplayer-agent-platform-runtime-worker:${TAG}" \
    "multiplayer-agent-platform-web:${TAG}" \
    multiplayer-agent-platform/research-report-agent:local \
    multiplayer-agent-platform/stdio-mcp-server:local
fi

echo "==> Installing the chart"
helm upgrade --install "$RELEASE" deploy/helm/agent-platform \
  -n "$NAMESPACE" --create-namespace \
  --set image.tag="$TAG" \
  --set secrets.secretEncryptionKey="$(openssl rand -base64 32 | tr -d '=')" \
  --set secrets.workerToken="$(openssl rand -hex 24)" \
  --set postgresql.password="$(openssl rand -hex 16)" \
  --set objectStore.secretKey="$(openssl rand -hex 16)" \
  --wait --timeout 10m

echo "==> Deploying the fixture Provider"
kubectl -n "$NAMESPACE" delete configmap e2e-mock-provider --ignore-not-found
kubectl -n "$NAMESPACE" create configmap e2e-mock-provider \
  --from-file=test/e2e/mock_provider.py --from-file=test/e2e/idp_key.py
kubectl -n "$NAMESPACE" apply -f test/e2e/kubernetes/mock-provider.yaml
kubectl -n "$NAMESPACE" rollout restart deploy/e2e-mock-provider
kubectl -n "$NAMESPACE" rollout status deploy/e2e-mock-provider --timeout=180s

echo "==> Port-forwarding the console"
kubectl -n "$NAMESPACE" port-forward "svc/${RELEASE}-agent-platform-web" \
  "${LOCAL_PORT}:8080" >/dev/null 2>&1 &
FORWARD_PID=$!
trap 'kill "$FORWARD_PID" 2>/dev/null || true' EXIT
sleep 5

echo "==> Running flows"
AGENT_PLATFORM_URL="http://localhost:${LOCAL_PORT}" \
  python3 test/e2e/run_all.py $FLOWS
