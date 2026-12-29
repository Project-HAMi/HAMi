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
# Checks that vgpu-init.sh replaces a changed library, because writing into the
# old file crashes the running containers that have it mapped.
set -euo pipefail

script=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/docker/vgpu-init.sh
tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT
mkdir "${tmp}/image" "${tmp}/host"
echo old >"${tmp}/mounted"
ln "${tmp}/mounted" "${tmp}/host/libvgpu.so"
echo new >"${tmp}/image/libvgpu.so"
sed "s|^SOURCE_DIR=.*|SOURCE_DIR=${tmp}/image|" "${script}" | sh -s "${tmp}/host"
[[ "$(cat "${tmp}/host/libvgpu.so" "${tmp}/mounted")" == $'new\nold' ]] || { echo "FAIL: the mapped library changed" >&2; exit 1; }
