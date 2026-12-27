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

# Checks util::install_helm with a stub download, so nothing is installed.
set -euo pipefail

util=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/util.sh
tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT
mkdir "${tmp}/work dir"

# install runs util::install_helm with the given checksum, or the right one.
install() {
  : >"${tmp}/log"
  LOG="${tmp}/log" SUM="${1:-}" TMPDIR="${tmp}/work dir" bash -euo pipefail -c '
    trap "echo caller trap >>\"\${LOG}\"" EXIT
    source "$1"
    util::cmd_exist() { return 1; }
    curl() { echo "echo installed \$* >>\"\${LOG}\""; }
    sha256sum() { cat >/dev/null; echo "${SUM:-${get_helm_sha256}}  -"; }
    util::install_helm
    echo returned >>"${LOG}"
  ' _ "${util}"
}

# check compares what ran and that no temporary file is left.
check() {
  if [[ "$(cat "${tmp}/log")" != "$1" || -n "$(ls -A "${tmp}/work dir")" ]]; then
    echo "FAIL: ran: $(cat "${tmp}/log"), left: $(ls -A "${tmp}/work dir")" >&2
    exit 1
  fi
}

install
check $'installed --version v3.22.1\nreturned\ncaller trap'
if install 0bad; then
  echo "FAIL: a wrong checksum was accepted" >&2
  exit 1
fi
check 'caller trap'
echo "util::install_helm tests passed"

# Checks util::vercomp and util::verify_go_version under set -euo pipefail.
vercomp_rc() {
  local rc=0
  bash -c 'source "$1"; util::vercomp "$2" "$3"' _ "${util}" "$1" "$2" || rc=$?
  echo "${rc}"
}

[[ "$(vercomp_rc 1.27.5 1.27.0)" == "1" ]]
[[ "$(vercomp_rc 1.27.0 1.27.0)" == "0" ]]
[[ "$(vercomp_rc 1.26.0 1.27.0)" == "2" ]]
[[ "$(vercomp_rc 1.27.1 1.27)" == "1" ]]
[[ "$(vercomp_rc 1.27.0 1.27)" == "0" ]]
[[ "$(vercomp_rc 1.27 1.27.1)" == "2" ]]

verify_go() {
  FAKE_GO_VERSION="$1" bash -c 'source "$1"; MIN_Go_VERSION=1.27.0; go() { echo "go version ${FAKE_GO_VERSION} linux/amd64"; }; util::verify_go_version' _ "${util}"
}

verify_go go1.27.5
verify_go go1.27.0
verify_go devel
old_go_out=''
old_go_rc=0
old_go_out=$(verify_go go1.26.0 2>&1) || old_go_rc=$?
if [[ ${old_go_rc} -ne 1 || "${old_go_out}" != *"Requires 1.27.0 or greater."* ]]; then
  echo "FAIL: expected exit 1 with version error for go1.26.0, got rc=${old_go_rc} output=${old_go_out}" >&2
  exit 1
fi
echo "util::vercomp and util::verify_go_version tests passed"
