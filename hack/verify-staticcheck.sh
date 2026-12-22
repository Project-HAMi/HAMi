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

REPO_ROOT=$(dirname "${BASH_SOURCE[0]}")/..
GOLANGCI_LINT_VER="v2.15.0"

cd "${REPO_ROOT}"
source "hack/util.sh"

lint_bin=golangci-lint
if util::cmd_exist golangci-lint; then
  echo "Using golangci-lint version:"
  golangci-lint version
else
  echo "Installing golangci-lint ${GOLANGCI_LINT_VER}"
  # https://golangci-lint.run/usage/install/#other-ci
  GOLANGCI_INSTALL_REF="6d2288e072e6f9c9bca28180cae9ce58a049c912"
  GOLANGCI_INSTALL_SHA256="1022ddb4d87ed252350ed03fc9677e250a4ae95cc6bcd4658c2a20a8a23d390f"
  GOLANGCI_INSTALL_SCRIPT=$(mktemp)
  trap 'rm -f "${GOLANGCI_INSTALL_SCRIPT}"' EXIT
  curl -sSfL "https://raw.githubusercontent.com/golangci/golangci-lint/${GOLANGCI_INSTALL_REF}/install.sh" -o "${GOLANGCI_INSTALL_SCRIPT}"
  echo "${GOLANGCI_INSTALL_SHA256}  ${GOLANGCI_INSTALL_SCRIPT}" | sha256sum -c -
  go_path=$(go env GOPATH)
  lint_dir="${go_path%%:*}/bin"
  sh "${GOLANGCI_INSTALL_SCRIPT}" -b "${lint_dir}" "${GOLANGCI_LINT_VER}"
  lint_bin="${lint_dir}/golangci-lint"
fi

if "${lint_bin}" run -v; then
  echo 'Congratulations!  All Go source files have passed staticcheck.'
else
  echo # print one empty line, separate from warning messages.
  echo 'Please review the above warnings.'
  echo 'If the above warnings do not make sense, feel free to file an issue.'
  exit 1
fi
