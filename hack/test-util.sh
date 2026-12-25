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

set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT

mkdir -p "${tmp}/bin" "${tmp}/work dir"
# Keep any preinstalled helm off PATH while providing required shell utilities.
for tool in bash dirname mktemp rm cat mkdir ls; do
  ln -s "$(command -v "${tool}")" "${tmp}/bin/${tool}"
done

cat >"${tmp}/bin/curl" <<'STUB'
#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = -o ]; then
    shift
    printf '%s\n' 'echo "stub helm install $*" >> "${TEST_LOG}"' >"$1"
    exit 0
  fi
  shift
done
exit 1
STUB

cat >"${tmp}/bin/sha256sum" <<'STUB'
#!/bin/sh
cat >/dev/null
exit "${TEST_SHA_STATUS:-0}"
STUB
chmod +x "${tmp}/bin/curl" "${tmp}/bin/sha256sum"

# 1. Success path: must not fail on exit with unbound get_helm_script, must
# remove the temp installer script, and must preserve caller EXIT traps.
export TEST_LOG="${tmp}/install.log"
: >"${TEST_LOG}"
TMPDIR="${tmp}/work dir" PATH="${tmp}/bin" bash -c '
  set -o errexit -o nounset -o pipefail
  trap "echo caller-trap-ran >> \"\${TEST_LOG}\"" EXIT
  source "$1/hack/util.sh"
  util::install_helm
  remaining=$(ls -A "${TMPDIR}")
  if [ -n "${remaining}" ]; then
    echo "FAIL: temp file leaked after util::install_helm returned: ${remaining}" >&2
    exit 1
  fi
' _ "${root}"
grep -Fq 'stub helm install --version v3.22.1' "${TEST_LOG}"
grep -Fq 'caller-trap-ran' "${TEST_LOG}"

# 2. Checksum failure path: must fail, must not execute installer, and must
# remove the temp installer script.
: >"${TEST_LOG}"
status=0
TMPDIR="${tmp}/work dir" PATH="${tmp}/bin" TEST_SHA_STATUS=1 bash -c '
  set -o errexit -o nounset -o pipefail
  source "$1/hack/util.sh"
  util::install_helm
' _ "${root}" || status=$?
[[ "${status}" -ne 0 ]]
if [[ -s "${TEST_LOG}" ]]; then
  echo "FAIL: installer ran after sha256sum failure" >&2
  exit 1
fi
if [[ -n "$(ls -A "${tmp}/work dir")" ]]; then
  echo "FAIL: temp file leaked after sha256sum failure" >&2
  exit 1
fi

# 3. Preinstalled helm path: must return without calling curl.
: >"${TEST_LOG}"
cat >"${tmp}/bin/helm" <<'STUB'
#!/bin/sh
exit 0
STUB
chmod +x "${tmp}/bin/helm"
TMPDIR="${tmp}/work dir" PATH="${tmp}/bin" bash -c '
  set -o errexit -o nounset -o pipefail
  source "$1/hack/util.sh"
  util::install_helm
' _ "${root}"
if [[ -s "${TEST_LOG}" ]]; then
  echo "FAIL: installer ran when helm was already installed" >&2
  exit 1
fi

echo 'util::install_helm tests passed'
