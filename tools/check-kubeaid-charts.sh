#!/bin/bash

# Renders clusteraid's values with the real charts of a KubeAid release : KUBEAID_VERSION, or the
# one k8s-compatibility.yaml says this clusteraid is built against.

set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

KUBEAID_VERSION="${KUBEAID_VERSION:-$(sed -n 's/^  release: //p' pkg/compatibility/k8s-compatibility.yaml)}"

dir="$(mktemp -d)"
trap 'rm -rf "${dir}"' EXIT

echo "check-kubeaid-charts: downloading KubeAid ${KUBEAID_VERSION}"
curl -fsSL --retry 3 --max-time 300 -o "${dir}/kubeaid.tar.gz" \
    "https://github.com/Obmondo/KubeAid/archive/${KUBEAID_VERSION}.tar.gz"
mkdir "${dir}/kubeaid"
tar -xzf "${dir}/kubeaid.tar.gz" -C "${dir}/kubeaid" --strip-components=1 \
    --wildcards '*/argocd-helm-charts/kubeaid-addons/*' '*/argocd-helm-charts/keycloakx/*' '*/argocd-helm-charts/netbird/*'

CLUSTERAID_TEST_KUBEAID_DIR="${dir}/kubeaid" go test -count=1 -run '^TestKubeAid(NetBirdChart|ChartsDatabaseRecovery|DrillDatabases)$' ./pkg/core/
