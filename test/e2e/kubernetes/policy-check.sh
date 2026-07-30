#!/usr/bin/env bash
# Verify that the Agent egress NetworkPolicy is actually enforced.
#
# The proxy is only a boundary if an Agent cannot route around it. On a CNI that
# ignores NetworkPolicy the policy object exists and does nothing, so this
# builds a cluster with Calico and asserts the block, with a positive control so
# a cluster that simply has no route out cannot make the test pass for free.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
CLUSTER="${CLUSTER:-agent-platform-calico}"
CALICO_VERSION="${CALICO_VERSION:-v3.29.1}"
NAMESPACE="${NAMESPACE:-agent-platform-runtime}"
KEEP="${KEEP:-false}"

cd "$REPO_ROOT"

if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  echo "==> Creating a kind cluster with no default CNI"
  kind create cluster --name "$CLUSTER" --config test/e2e/kubernetes/kind-calico.yaml

  echo "==> Installing Calico ${CALICO_VERSION}"
  kubectl apply -f "https://raw.githubusercontent.com/projectcalico/calico/${CALICO_VERSION}/manifests/calico.yaml"
  kubectl -n kube-system rollout status daemonset/calico-node --timeout=600s
  kubectl wait --for=condition=Ready nodes --all --timeout=300s
fi
if [ "$KEEP" != "true" ]; then
  trap 'kind delete cluster --name "$CLUSTER"' EXIT
fi

echo "==> Granting the worker its namespace permissions"
kubectl apply -f docs/examples/kubernetes-rbac.yaml

echo "==> Running the enforcement tests"
KUBERNETES_API_URL="$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')" \
KUBERNETES_TOKEN="$(kubectl -n "$NAMESPACE" create token agent-platform-worker --duration=1h)" \
KUBERNETES_CA_CERT="$(kubectl config view --minify --raw \
  -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d)" \
KUBERNETES_POLICY_ENFORCED=true \
RUNTIME_NAMESPACE="$NAMESPACE" \
  go test ./internal/worker -run IntegrationPolicy -v -count=1 -timeout 15m
