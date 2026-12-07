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
export PATH="${root}/hack/testdata/license-checker:${PATH}"
for scenario in success missing error; do
  status=0
  output=$(TEST_LICENSE_CASE="${scenario}" bash "${root}/hack/verify-license.sh" 2>&1) || status=$?
  case "${scenario}" in
    success) [[ ${status} -eq 0 && ${output} == *'All files have passed'* ]] ;;
    missing) [[ ${status} -eq 1 && ${output} == *'missing.go'* ]] ;;
    error) [[ ${status} -eq 2 && ${output} == *'checker failed'* && ${output} != *'All files have passed'* ]] ;;
  esac
done
echo 'verify-license tests passed'
