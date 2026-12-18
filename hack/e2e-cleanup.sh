#!/usr/bin/env bash
# Copyright 2026 The HAMi Authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# You may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Both repositories run this under the same exclusive GPU runner lock.
set -euo pipefail

run=${HAMI_E2E_RUN:?missing E2E job identity}
lock=${HAMI_E2E_LOCK_DIR:-/tmp/hami-e2e-runner.lock.d}
if ! [[ $run =~ ^[0-9]+-[0-9]+-[0-9]+-[0-9]+$ ]] || ! grep -Fxq "e2e_run=$run" "$lock/info"; then
  echo "Refusing cleanup without the shared runner lock for $run" >&2
  exit 1
fi

# At startup no other shared job is active. At exit only touch this attempt.
selector="hami.io/e2e-runner=shared-gpu,hami.io/e2e-run"
case "${1:-}" in
  recover) owner="" ;;
  finish) owner=$run; selector+="=$run" ;;
  *) echo "Usage: $0 recover|finish" >&2; exit 2 ;;
esac

kube=(kubectl --kubeconfig "${KUBE_CONF:-${HOME}/.kube/config}" --request-timeout=30s)
restore_cordons() {
  "${kube[@]}" get nodes -o json | jq -rc --arg owner "$owner" '
    .items[].metadata
    | select(.annotations["hami.io/e2e-cordon"] != null)
    | (.annotations["hami.io/e2e-cordon"] | fromjson) as $state
    | if ($state | keys) != ["current","previous","run"] or
         ($state | any(.[]; . != null and type != "string")) or
         ($state.run | type != "string" or length == 0)
      then error("invalid cordon recovery data on " + .name)
      elif $owner != "" and $owner != $state.run then empty
      elif .annotations["hami.io/device-cordon"] != $state.current
      then error("cordon changed outside the test on " + .name)
      else .name + " " + ({metadata: {resourceVersion, annotations: {
        "hami.io/device-cordon": $state.previous,
        "hami.io/e2e-cordon": null
      }}} | tojson) end
  ' | while read -r node patch; do
    "${kube[@]}" patch node "$node" --type=merge -p "$patch" || return 1
  done
}

# Attempt independent cleanups even if one fails. Never deploy on a dirty runner.
status=0
restore_cordons || status=1
flags=(--selector "$selector" --ignore-not-found --timeout=90s)
"${kube[@]}" delete namespaces "${flags[@]}" || status=1
for ns in default hami-system; do
  "${kube[@]}" delete pods --namespace "$ns" "${flags[@]}" || status=1
done
exit "$status"
