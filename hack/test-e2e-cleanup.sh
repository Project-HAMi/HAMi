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

set -euo pipefail

cd "$(dirname "$0")"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export tmp
cat >"$tmp/kubectl" <<'MOCK'
#!/usr/bin/env bash
set -eu
shift 3 # kubeconfig and request timeout
case "$1 $2" in
  "get nodes") cat "$tmp/nodes" ;;
  "patch node") echo "$3 $6" >> "$tmp/patches" ;;
  "delete namespaces"|"delete pods")
    echo "$*" >> "$tmp/deletes"
    [[ $2 != namespaces || -z ${FAIL_NAMESPACES:-} ]] ;;
  *) exit 1 ;;
esac
MOCK
chmod +x "$tmp/kubectl"
export PATH="$tmp:$PATH" HAMI_E2E_LOCK_DIR="$tmp/lock" HAMI_E2E_RUN=12-304-2-0
bash e2e-runner-lock.sh acquire
if HAMI_E2E_RUN=13-305-1-0 bash e2e-cleanup.sh recover 2>"$tmp/error"; then
  echo "cleanup ran without owning the lock" >&2
  exit 1
fi
grep -q "Refusing cleanup" "$tmp/error"
test ! -e "$tmp/deletes"
if HAMI_E2E_RUN=12-304-1-0 bash e2e-runner-lock.sh release 2>"$tmp/error"; then
  echo "another attempt released the lock" >&2
  exit 1
fi
grep -q 'Refusing to release' "$tmp/error"

# Interruption while all GPUs were cordoned, while one was free, and an
# unrelated operator cordon. Only the first two nodes should change.
jq -n '
  def node($name; $current; $previous):
    {metadata: {name: $name, resourceVersion: "42", annotations: {
      "hami.io/device-cordon": $current,
      "hami.io/e2e-cordon": ({current: $current, previous: $previous, run: (if $name == "a" then "13-305-1-0" else env.HAMI_E2E_RUN end)} | tojson)
    }}};
  {items: [
    node("a"; "GPU-1"; null),
    (node("b"; null; " GPU-1, GPU-2 ") | del(.metadata.annotations["hami.io/device-cordon"])),
    (node("c"; "GPU-3"; null) | del(.metadata.annotations["hami.io/e2e-cordon"]))
  ]}' > "$tmp/nodes"
bash e2e-cleanup.sh recover
diff -u - "$tmp/patches" <<'EXPECTED'
a {"metadata":{"resourceVersion":"42","annotations":{"hami.io/device-cordon":null,"hami.io/e2e-cordon":null}}}
b {"metadata":{"resourceVersion":"42","annotations":{"hami.io/device-cordon":" GPU-1, GPU-2 ","hami.io/e2e-cordon":null}}}
EXPECTED

check_deletes() {
  diff -u - "$tmp/deletes" <<EXPECTED
delete namespaces --selector $1 --ignore-not-found --timeout=90s
delete pods --namespace default --selector $1 --ignore-not-found --timeout=90s
delete pods --namespace hami-system --selector $1 --ignore-not-found --timeout=90s
EXPECTED
  : > "$tmp/deletes"
}
selector="hami.io/e2e-runner=shared-gpu,hami.io/e2e-run"
check_deletes "$selector"

# Even if namespace deletion fails, finish the other cleanups and fail the step.
tail -1 "$tmp/patches" > "$tmp/current"
: > "$tmp/patches"
if FAIL_NAMESPACES=1 bash e2e-cleanup.sh finish; then
  echo "expected a namespace cleanup failure" >&2
  exit 1
fi
diff -u "$tmp/current" "$tmp/patches"
check_deletes "$selector=$HAMI_E2E_RUN"

# A concurrent operator change must not be overwritten.
jq '.items = [.items[0]] | .items[0].metadata.annotations["hami.io/device-cordon"] = "GPU-2"' \
  "$tmp/nodes" > "$tmp/changed"
mv "$tmp/changed" "$tmp/nodes"
: > "$tmp/patches"
if bash e2e-cleanup.sh recover 2>"$tmp/error"; then
  echo "expected a cordon conflict" >&2
  exit 1
fi
grep -q 'cordon changed outside the test on a' "$tmp/error"
test ! -s "$tmp/patches"
check_deletes "$selector"
bash e2e-runner-lock.sh release
