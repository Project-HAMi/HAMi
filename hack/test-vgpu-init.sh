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

# Checks that docker/vgpu-init.sh installs a changed library without touching
# the file that running containers have mapped, that it reports failures, and
# that two runs at the same time do not disturb each other.
set -euo pipefail

script=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/docker/vgpu-init.sh
tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

# init <image> [destination] runs the script as if <image> were the source
# directory, which only exists in the container image.
init() {
  sed "s|^SOURCE_DIR=.*|SOURCE_DIR=\"$1\"|" "${script}" >"$1.sh"
  sh "$1.sh" "${2:-${tmp}/host}/" >"$1.log" 2>&1
}

no_leftovers() {
  [[ -z "$(find "${tmp}/host" -name '.vgpu-init.*' -o -name '*.tmp')" ]] || fail "$1: a temporary file is left"
}

# new_image <name> <library content> creates a source directory.
new_image() {
  mkdir -p "${tmp}/$1/sub"
  echo "$2" >"${tmp}/$1/libvgpu.so.v1"
  chmod 644 "${tmp}/$1/libvgpu.so.v1"
  echo validator >"${tmp}/$1/sub/vgpuvalidator"
  echo /wrong/libvgpu.so >"${tmp}/$1/ld.so.preload"
}

lib="${tmp}/host/libvgpu.so.v1"
new_image old old
new_image new new

echo "installation and update"
(umask 022 && init "${tmp}/old") || fail "the installation failed"
[[ "$(cat "${lib}")" == old ]] || fail "the library was not installed"
[[ "$(stat -c %a "${lib}")" == 644 ]] || fail "containers that do not run as root cannot read the library"
[[ "$(cat "${tmp}/host/sub/vgpuvalidator")" == validator ]] || fail "a file in a subdirectory was not installed"
[[ "$(cat "${tmp}/host/ld.so.preload")" == "${tmp}/host/libvgpu.so" ]] || fail "ld.so.preload does not name the installed library"

# A hard link stays on the inode, as the mount of a running container does.
ln "${lib}" "${tmp}/mounted"
ln "${tmp}/host/ld.so.preload" "${tmp}/preload"
init "${tmp}/old" || fail "a run without changes failed"
[[ "${lib}" -ef "${tmp}/mounted" ]] || fail "an unchanged library was replaced"

init "${tmp}/new" || fail "the update failed"
[[ "$(cat "${lib}")" == new ]] || fail "the changed library was not installed"
[[ "$(cat "${tmp}/mounted")" == old ]] || fail "the library of a running container was overwritten"
[[ ! "${tmp}/host/ld.so.preload" -ef "${tmp}/preload" ]] || fail "ld.so.preload was written in place"
no_leftovers "update"

echo "failures"
# A cp that fails after a part of the file, as on a full disk.
mkdir "${tmp}/bin"
cat >"${tmp}/bin/cp" <<'EOF'
#!/bin/sh
printf par >"$2"
exit 1
EOF
chmod +x "${tmp}/bin/cp"
if PATH="${tmp}/bin:${PATH}" init "${tmp}/old"; then
  fail "a failed copy was not reported"
fi
[[ "$(cat "${lib}")" == new ]] || fail "a failed copy damaged the installed library"
no_leftovers "failed copy"

# A container runtime creates a directory when it mounts a file that is missing.
for name in libvgpu.so.v1 ld.so.preload; do
  rm "${tmp}/host/${name}"
  mkdir "${tmp}/host/${name}"
  if init "${tmp}/new"; then
    fail "a directory in place of ${name} was not reported"
  fi
  [[ -z "$(ls -A "${tmp}/host/${name}")" ]] || fail "${name} was moved into a directory"
  no_leftovers "directory in place of ${name}"
  rmdir "${tmp}/host/${name}"
  init "${tmp}/new" || fail "the next run did not install ${name}"
done

if init "${tmp}/missing"; then
  fail "a missing source directory was not reported"
fi
no_leftovers "missing source directory"
if init "${tmp}/new" "${lib}/vgpu"; then
  fail "a destination that cannot be created was not reported"
fi

echo "two runs at the same time"
# The first run stops after its copy until the second run is complete.
cat >"${tmp}/bin/cp" <<EOF
#!/bin/sh
$(command -v cp) "\$@" || exit 1
[ ! -e "${tmp}/copied" ] || exit 0
touch "${tmp}/copied"
i=0
while [ ! -e "${tmp}/resume" ] && [ \$i -lt 100 ]; do sleep 0.1; i=\$((i + 1)); done
EOF
rm "${lib}"
PATH="${tmp}/bin:${PATH}" init "${tmp}/old" &
first=$!
for _ in {1..100}; do
  [[ ! -e "${tmp}/copied" ]] || break
  sleep 0.1
done
[[ -e "${tmp}/copied" ]] || fail "the first run did not start"
init "${tmp}/new" || fail "the second run failed"
[[ "$(cat "${lib}")" == new ]] || fail "the second run did not install its library"
touch "${tmp}/resume"
wait "${first}" || fail "the first run failed because of the second"
[[ "$(cat "${lib}")" == old ]] || fail "the first run installed the wrong library"
no_leftovers "two runs"

echo "vgpu-init.sh tests passed"
