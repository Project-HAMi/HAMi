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
mkdir -p "${tmp}/bin" "${tmp}/gopath/bin"
# Keep system linters out of the child PATH while providing its shell utilities.
for tool in bash dirname mktemp rm cat mkdir cp; do
  ln -s "$(command -v "${tool}")" "${tmp}/bin/${tool}"
done
export TEST_GOPATH="${tmp}/gopath:${tmp}/second" TEST_LOG="${tmp}/log"
cat > "${tmp}/bin/go" <<'STUB'
#!/bin/sh
[ "$1 $2" = "env GOPATH" ] && printf '%s\n' "$TEST_GOPATH"
STUB
cat > "${tmp}/bin/curl" <<'STUB'
#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = -o ]; then shift; : > "$1"; exit 0; fi
  shift
done
exit 1
STUB
cat > "${tmp}/bin/sha256sum" <<'STUB'
#!/bin/sh
cat >/dev/null
STUB
cat > "${tmp}/bin/sh" <<'STUB'
#!/bin/sh
shift
[ "$1" = -b ] || exit 1
shift
mkdir -p "$1"
cp "$TEST_LINTER" "$1/golangci-lint"
STUB
cat > "${tmp}/linter" <<'STUB'
#!/bin/sh
printf '%s\n' "$*" >> "$TEST_LOG"
STUB
chmod +x "${tmp}/bin/"{go,curl,sha256sum,sh} "${tmp}/linter"
export TEST_LINTER="${tmp}/linter"
PATH="${tmp}/bin" bash "${root}/hack/verify-staticcheck.sh"
grep -Fx 'run -v' "${TEST_LOG}" >/dev/null
# A preinstalled linter on PATH must still be used without installing.
: > "${TEST_LOG}"
cp "${TEST_LINTER}" "${tmp}/bin/golangci-lint"
PATH="${tmp}/bin" bash "${root}/hack/verify-staticcheck.sh"
grep -Fx 'version' "${TEST_LOG}" >/dev/null
grep -Fx 'run -v' "${TEST_LOG}" >/dev/null
printf '%s\n' 'verify-staticcheck path tests passed'
