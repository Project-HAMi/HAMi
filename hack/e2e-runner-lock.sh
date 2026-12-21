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

# The directory persists across Actions steps. A separate, stable flock guards
# changes to its owner and stays held throughout e2e-cleanup.sh.
set -euo pipefail

LOCK_DIR=${HAMI_E2E_LOCK_DIR:-/tmp/hami-e2e-runner.lock.d}
WAIT_INTERVAL=${HAMI_E2E_LOCK_WAIT_INTERVAL:-30}
TIMEOUT=${HAMI_E2E_LOCK_TIMEOUT:-7200}
STALE_AFTER=${HAMI_E2E_LOCK_STALE_AFTER:-14400}
run=${HAMI_E2E_RUN:?missing E2E job identity}
exec 9>>"$LOCK_DIR.guard"

# The step shell exits after acquire. Runner.Worker lives for the whole job.
worker_pid() {
  local pid=$PPID parent name
  if [[ ${GITHUB_ACTIONS:-} != true ]]; then
    echo "$pid"
    return
  fi
  while (( pid > 1 )); do
    read -r parent name < <(ps -o ppid=,comm= -p "$pid")
    if [[ $name == Runner.Worker ]]; then
      echo "$pid"
      return
    fi
    pid=$parent
  done
  echo "Cannot identify the Actions worker for $run" >&2
  return 1
}

# Rename before unlinking so interruption cannot leave an empty lock.
retire_lock() {
  local retired
  retired=$(mktemp -d "$LOCK_DIR.XXXXXX")
  mv -T "$LOCK_DIR" "$retired"
  rm "$retired/info"
  rmdir "$retired"
}

acquire_lock() {
  local worker started=$SECONDS mtime holder pending
  worker=$(worker_pid)
  while true; do
    local remaining=$(( TIMEOUT - (SECONDS - started) ))
    if (( remaining < 0 )) || ! flock -w "$remaining" 9; then
      echo "Timed out waiting for shared E2E runner lock: $LOCK_DIR" >&2
      exit 1
    fi
    if [[ -d $LOCK_DIR ]]; then
      mtime=$(stat -c %Y "$LOCK_DIR")
      if (( $(date +%s) - mtime > STALE_AFTER )); then
        holder=$(sed -n 's/^worker_pid=//p' "$LOCK_DIR/info")
        if ! [[ $holder =~ ^[1-9][0-9]*$ ]]; then
          echo "Cannot verify expired lock owner. Inspect $LOCK_DIR/info manually." >&2
          exit 1
        fi
        if [[ ! -d /proc/$holder ]]; then
          echo "Removing expired E2E lock after worker $holder exited"
          retire_lock
        else
          echo "Expired E2E lock still has live worker $holder, waiting"
        fi
      fi
    fi
    if [[ ! -d $LOCK_DIR ]]; then
      # Publish the complete record atomically, even if acquire is cancelled.
      pending=$(mktemp -d "$LOCK_DIR.XXXXXX")
      cat > "$pending/info" <<INFO
repository=${GITHUB_REPOSITORY:-unknown}
run_id=${GITHUB_RUN_ID:-unknown}
e2e_run=$run
run_attempt=${GITHUB_RUN_ATTEMPT:-unknown}
workflow=${GITHUB_WORKFLOW:-unknown}
job=${GITHUB_JOB:-unknown}
actor=${GITHUB_ACTOR:-unknown}
worker_pid=$worker
started_at=$(date +"%Y-%m-%dT%H:%M:%S%z")
INFO
      mv -T "$pending" "$LOCK_DIR"
      echo "Acquired shared E2E runner lock for $run"
      return
    fi
    sed 's/^/  /' "$LOCK_DIR/info"
    flock -u 9
    if (( remaining == 0 )); then
      echo "Timed out waiting for shared E2E runner lock: $LOCK_DIR" >&2
      exit 1
    fi
    sleep "$(( WAIT_INTERVAL < remaining ? WAIT_INTERVAL : remaining ))"
  done
}

release_lock() {
  flock 9
  [[ -d $LOCK_DIR ]] || return 0
  # Cancellation can occur either before or after publishing our record.
  if [[ ! -r "$LOCK_DIR/info" ]]; then
    echo "Cannot verify owner of $LOCK_DIR" >&2
    return 1
  fi
  if ! grep -Fxq "e2e_run=$run" "$LOCK_DIR/info"; then
    echo "Skipping release of another job's lock"
    return 0
  fi
  retire_lock
  echo "Released shared E2E runner lock for $run"
}

case "${1:-}" in
  acquire) acquire_lock ;;
  release) release_lock ;;
  *) echo "Usage: $0 acquire|release" >&2; exit 2 ;;
esac
