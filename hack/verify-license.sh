#!/usr/bin/env bash
# Copyright 2024 The HAMi Authors.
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

set -o errexit
set -o nounset
set -o pipefail
set -ex

REPO_ROOT=$(dirname "${BASH_SOURCE[0]}")/..
cd "${REPO_ROOT}"

if ADDLICENSE_BIN=$(command -v addlicense); then
  :
else
  go install github.com/google/addlicense@v1.2.0
  bin_dir=$(go env GOBIN)
  if [[ -z "${bin_dir}" ]]; then
    go_path=$(go env GOPATH)
    bin_dir="${go_path%%:*}/bin"
  fi
  ADDLICENSE_BIN="${bin_dir}/addlicense"
fi

# verify presence of license headers and exit with non-zero code if missing
check_status=0
missing_license_header_files="$("${ADDLICENSE_BIN}" \
  -check \
  -ignore "benchmarks/**" \
  -ignore "charts/**" \
  -ignore "docker/**" \
  -ignore "examples/**" \
  -ignore "lib/**" \
  -ignore "libvgpu/**" \
  -ignore "third_party/**" \
  -ignore "vendor/**" \
  -ignore "_output/**" \
  -ignore ".github/**" \
  -ignore "**/*.md" \
  -ignore "**/*.yaml" \
  -ignore "**/*.yml" \
  -ignore "**/*.json" \
  -ignore ".idea/**" \
  .)" || check_status=$?

if [[ "$missing_license_header_files" ]]; then
  echo "Files with no license header detected:"
  echo "$missing_license_header_files"
  echo "Please add all missing license headers."
  exit 1
fi

if (( check_status != 0 )); then
  echo "License checker failed with status ${check_status}." >&2
  exit "${check_status}"
fi

echo "Congratulations! All files have passed license header check."
