#!/usr/bin/env bash
# Copyright 2026 The HAMi Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Fakes four NVIDIA GPUs on one worker node and runs the cordon specs, no GPU
# needed. Covers AMD too if hack/e2e-amd-mock.sh registered fake AMD GPUs before.
# Needs HAMi installed. Usage: hack/e2e-nvidia-mock.sh [kubeconfig]
#
# Uses a kind worker without fake AMD GPUs. The AMD backend reloads its node on
# every sync, which would also refresh the NVIDIA cordon and hide a stale cache.
# It overwrites the node's GPU inventory, so it refuses nodes that are not kind
# or already report real NVIDIA GPUs.

set -o errexit
set -o nounset
set -o pipefail

KUBE_CONF=${1:-"${HOME}/.kube/config"}
REPO_ROOT=$(dirname "${BASH_SOURCE[0]}")/..
cd "${REPO_ROOT}"

NODE=$(kubectl --kubeconfig "${KUBE_CONF}" get nodes -l '!node-role.kubernetes.io/control-plane' -o json |
  jq -r '[.items[]
    | select((.spec.providerID // "") | startswith("kind://"))
    | select(.metadata.annotations["hami.io/node-amd-register"] == null)
    | select((.metadata.annotations["hami.io/node-nvidia-register"] // "[]")
        | fromjson? // [{}] | all(.id // "" | startswith("GPU-nvmock-")))
  ][0].metadata.name // empty')
if [ -z "${NODE}" ]; then
  echo "Error: no kind worker without real NVIDIA or fake AMD GPUs, add one for the fake NVIDIA GPUs" >&2
  exit 1
fi
echo "Registering four fake NVIDIA GPUs on ${NODE}"

# 24 GiB each, split 10 ways like the default deviceSplitCount
DEVICES=$(jq -nc '[range(4) | {
  id: "GPU-nvmock-\(.)", index: ., count: 10, devmem: 24576, devcore: 100,
  type: "NVIDIA-NVIDIA GeForce RTX 3090", numa: 0, mode: "hami-core", health: true}]')
kubectl --kubeconfig "${KUBE_CONF}" annotate node "${NODE}" "hami.io/node-nvidia-register=${DEVICES}" --overwrite
kubectl --kubeconfig "${KUBE_CONF}" patch node "${NODE}" --subresource=status --type=merge \
  -p '{"status":{"capacity":{"nvidia.com/gpu":"40"},"allocatable":{"nvidia.com/gpu":"40"}}}'

GINKGO_VERSION=$(go list -m -f '{{.Version}}' github.com/onsi/ginkgo/v2)
go run "github.com/onsi/ginkgo/v2/ginkgo@${GINKGO_VERSION}" \
  run -v -r --fail-fast ./test/e2e/cordon/ -- --kubeconfig="${KUBE_CONF}"
