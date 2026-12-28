#!/usr/bin/env bash
# ppu-mig-ctl — 810E PPU MIG 切分运维工具（drain → apply → verify）
#
# 封装 DEPLOY.md 附录 A 的手动流程，消除三个高频踩坑：
#   1. 切分前未释放设备 fd（gpu_exporter / 官方插件持有）→ ppu-smi 报错；
#   2. 切分后未等 device plugin / annotator 刷新 → allocatable 与注解滞后；
#   3. 忘记 uncordon / 恢复 exporter → 节点长期 NotReady 或监控缺失。
#
# 用法（在目标节点上以 root 运行；kubectl 部分需 KUBECONFIG）：
#   ppu-mig-ctl.sh drain <卡号>...                    # 停 exporter、卸官方插件、cordon、等 fd 释放
#   ppu-mig-ctl.sh enable <卡号> <GI档位,...>          # ppu-smi -mig 1 + mig -cgi <档位> -C
#   ppu-mig-ctl.sh disable <卡号>...                  # ppu-smi -mig 0
#   ppu-mig-ctl.sh recreate-mig <卡号> <gi-id>        # 单 GI 实例级重建（同卡邻居不动，排障用）
#   ppu-mig-ctl.sh verify [--timeout 360]             # ppu-smi/注解/allocatable 三方核对
#   ppu-mig-ctl.sh restore                            # uncordon、恢复 exporter、（方式一）重装官方插件
#
# 环境变量：
#   PPU_SMI        ppu-smi 路径（默认 /usr/bin/ppu-smi）
#   PLUGIN_MODE    official|self（默认 self：自研插件不持有设备 fd，无需卸载）
#   VERIFY_TIMEOUT verify 等待刷新的超时秒数（默认 360，annotator 周期 5 分钟）
#
# 示例（卡 0 开 MIG 切 2×4g48gb）：
#   ./ppu-mig-ctl.sh drain 0
#   ./ppu-mig-ctl.sh enable 0 4g48gb,4g48gb
#   ./ppu-mig-ctl.sh verify
#   ./ppu-mig-ctl.sh restore
#
# 回滚：disable 后布局注解与 allocatable 由 verify 确认刷新即可。

set -euo pipefail

PPU_SMI=${PPU_SMI:-/usr/bin/ppu-smi}
PLUGIN_MODE=${PLUGIN_MODE:-self}
VERIFY_TIMEOUT=${VERIFY_TIMEOUT:-360}
ANNOTATION_KEY="alibabacloud.com/ppu-mig-layout"

log()  { echo "[ppu-mig-ctl] $*"; }
fail() { echo "[ppu-mig-ctl] ERROR: $*" >&2; exit 1; }

usage() {
  sed -n '2,25p' "$0" | sed 's/^# \{0,1\}//'
  exit 1
}

need_root() {
  [ "$(id -u)" -eq 0 ] || fail "must run as root (ppu-smi requires it)"
}

# kctl 包装 kubectl：用户 export KUBECONFIG 即可。无 kubectl 时返回 1。
kctl() {
  command -v kubectl >/dev/null 2>&1 || return 1
  kubectl "$@"
}

node_name() {
  echo "${NODE_NAME:-$(hostname)}"
}

# wait_fd_free 等待目标卡设备 fd 释放；超时仅告警（某些环境 exporter
# 与 fuser 行为不同），由 verify 兜底。
wait_fd_free() {
  local card="$1" waited=0
  local dev="/dev/alixpu_ppu${card}"
  [ -e "$dev" ] || { log "no $dev on this node, skip fd check"; return 0; }
  while fuser "$dev" >/dev/null 2>&1; do
    if [ "$waited" -ge 120 ]; then
      log "WARNING: $dev still held after ${waited}s; check: fuser -v $dev"
      return 0
    fi
    sleep 5; waited=$((waited + 5))
  done
  log "$dev released (${waited}s waited)"
}

# ---------------------------------------------------------------------------
cmd_drain() {
  need_root
  [ $# -ge 1 ] || usage
  kctl cordon "$(node_name)" && log "node $(node_name) cordoned" \
    || log "kubectl unavailable/failed, skip cordon (单节点或无 K8s 时可忽略)"
  systemctl stop gpu_exporter 2>/dev/null \
    && log "gpu_exporter stopped" || log "gpu_exporter not running, skip"
  if [ "$PLUGIN_MODE" = "official" ]; then
    kctl -n kube-system delete ds ack-ppu-device-plugin --ignore-not-found \
      && log "official device plugin removed" \
      || log "kubectl unavailable, remove the official plugin manually"
  fi
  for card in "$@"; do
    wait_fd_free "$card"
  done
  log "drain done. Now run: $0 enable <卡号> <GI档位,...>"
}

# ---------------------------------------------------------------------------
cmd_enable() {
  need_root
  [ $# -eq 2 ] || usage
  local card="$1" specs="$2"
  # 防坑核心：fd 未释放时 ppu-smi 会失败或留下半切分状态，硬检查。
  local dev="/dev/alixpu_ppu${card}"
  if [ -e "$dev" ] && fuser "$dev" >/dev/null 2>&1; then
    fail "$dev is still held (fuser); run '$0 drain $card' first"
  fi
  "$PPU_SMI" -mig 1 -i "$card"
  # -i 限定目标卡：实测 ppu-smi mig 的 -cgi 不带 -i 时作用域是全部
  # MIG-enabled 卡，多卡组内会误切其他卡（810E 演练实锤）。
  "$PPU_SMI" mig -i "$card" -cgi "$specs" -C
  log "card $card: MIG enabled with GI [$specs]"
  "$PPU_SMI" -L
  log "next: $0 verify   # 等 device plugin / annotator 刷新并三方核对"
}

# ---------------------------------------------------------------------------
cmd_disable() {
  need_root
  [ $# -ge 1 ] || usage
  for card in "$@"; do
    local dev="/dev/alixpu_ppu${card}"
    if [ -e "$dev" ] && fuser "$dev" >/dev/null 2>&1; then
      fail "$dev is still held (fuser); run '$0 drain $card' first"
    fi
  done
  for card in "$@"; do
    "$PPU_SMI" -mig 0 -i "$card"
    log "card $card: MIG disabled (whole card)"
  done
  "$PPU_SMI" -L
}

# ---------------------------------------------------------------------------
# verify 三方核对：ppu-smi 实际切分 / 节点布局注解 / node allocatable。
# 一致才退出 0；超时退出 1（附排查提示）。
# 注：jsonpath 必须用 escaped-dot 写法（quoted-key `['a.com/key']` 在
# kubectl v1.28 实测返回空，810E 演练实锤）。
cmd_verify() {
  need_root
  local timeout="$VERIFY_TIMEOUT" waited=0
  while [ $# -gt 0 ]; do
    case "$1" in
      --timeout) timeout="$2"; shift 2 ;;
      *) usage ;;
    esac
  done

  log "== ppu-smi 实际布局 =="
  "$PPU_SMI" -L
  "$PPU_SMI" mig -lgi 2>/dev/null || true
  "$PPU_SMI" mig -lci 2>/dev/null || true

  kctl get node "$(node_name)" >/dev/null 2>&1 \
    || fail "kubectl get node failed: export KUBECONFIG first (e.g. /etc/kubernetes/admin.conf)"

  # MIG 实例数 = ppu-smi -L 里 MIG-UUID 行数。
  local smi_migs
  smi_migs=$("$PPU_SMI" -L | grep -c 'MIG-' || true)

  log "waiting up to ${timeout}s for annotator (${ANNOTATION_KEY}) and allocatable to converge ..."
  while [ "$waited" -lt "$timeout" ]; do
    # 注解 devices 里 MIG 实例（id 形如 ppuN-giG-ciC）计数。
    local anno_migs
    anno_migs=$(kctl get node "$(node_name)" \
      -o jsonpath='{.metadata.annotations.alibabacloud\.com/ppu-mig-layout}' 2>/dev/null \
      | grep -o '"id":"ppu[0-9]*-gi[0-9]*-ci[0-9]*"' | wc -l || true)
    # allocatable 里全部 ppu-<spec> MIG 资源实例数之和。
    local alloc_migs
    alloc_migs=$(kctl get node "$(node_name)" -o json 2>/dev/null | python3 -c "
import json,sys
try:
    n=json.load(sys.stdin)
    print(sum(int(v) for k,v in n['status']['allocatable'].items()
              if k.startswith('alibabacloud.com/ppu-')))
except Exception:
    print(-1)
" || true)
    if [ "$anno_migs" -eq "$smi_migs" ] 2>/dev/null && [ "$alloc_migs" -eq "$smi_migs" ] 2>/dev/null; then
      log "converged: annotation=${anno_migs} allocatable=${alloc_migs} ppu-smi=${smi_migs} MIG instance(s) match"
      break
    fi
    sleep 10; waited=$((waited + 10))
  done

  [ "$waited" -lt "$timeout" ] \
    || fail "annotation/allocatable did not converge in ${timeout}s (smi=${smi_migs} anno=${anno_migs:-?} alloc=${alloc_migs:-?}). Check: 1) plugin DS Pod 日志 (kubectl -n kube-system logs -l app.kubernetes.io/component=hami-ppu-device-plugin --tail=50；存量 systemd 节点用 journalctl -u ppu-mig-device-plugin) 2) annotator 周期（--topo-annotate-interval，默认 5 分钟）3) kubectl describe node 事件；Pod 模式可 kubectl -n kube-system rollout restart ds/ppu-mig-device-plugin-ds 强制刷新"

  log "== node allocatable（PPU 相关）=="
  kctl get node "$(node_name)" -o json \
    | grep -o '"alibabacloud.com/ppu[^"]*": {[^}]*}' || true
  log "verify done. next: $0 restore"
}

# ---------------------------------------------------------------------------
# recreate-mig：单 GI 实例级重建（排障用）——-dci → -dgi → -cgi 同档位
# 同 placement 原位重建，同卡其他实例不动（实例级 API 实测见 DEPLOY.md
# 附录 A.3）。适用：单实例僵死/fd 泄漏，不想整卡 disable 伤邻居。
# 前置：先 drain（fd 必须释放），重建后跑 verify。
cmd_recreate_mig() {
  need_root
  [ $# -eq 2 ] || usage
  local card="$1" gi="$2"
  local dev="/dev/alixpu_ppu${card}"
  [ -e "$dev" ] && ! fuser "$dev" >/dev/null 2>&1 \
    || fail "$dev is (still) held; run '$0 drain $card' first"

  # ppu-smi 表格列间是空格对齐（列内无竖线，-F'|' 分列恒空，810E 实锤）。
  # -lgi 数据行分词（行首"|"占$1）：$2=PPU $3="MIG" $4=profile $5=profileID $6=giID $7=placement
  local info
  info=$("$PPU_SMI" mig -lgi -i "$card" | awk -v c="$card" -v g="$gi" \
    '$2==c && $6==g {print $4, $7}')
  [ -n "$info" ] || fail "GI $gi not found on card $card (ppu-smi mig -lgi -i $card)"
  local profile placement
  profile=$(echo "$info" | awk '{print $1}')
  placement=$(echo "$info" | awk '{print $2}' | cut -d: -f1)
  log "card $card GI $gi: profile=$profile placement=$placement — destroying instances"

  # -lci 数据行分词（行首"|"占$1）：$2=PPU $3=giID $4="MIG" $5=ciName $6=profileID $7=ciID $8=placement
  local cis
  cis=$("$PPU_SMI" mig -lci -i "$card" | awk -v c="$card" -v g="$gi" \
    '$2==c && $3==g {print $7}')
  local ci
  for ci in $cis; do
    "$PPU_SMI" mig -dci -i "$card" -gi "$gi" -ci "$ci"
  done
  "$PPU_SMI" mig -dgi -i "$card" -gi "$gi"
  log "recreating GI $gi: profile=$profile placement=$placement"
  "$PPU_SMI" mig -cgi "${profile}:${placement}" -C -i "$card"
  "$PPU_SMI" -L
  log "next: $0 verify   # 等刷新并三方核对"
}

# ---------------------------------------------------------------------------
cmd_restore() {
  need_root
  kctl uncordon "$(node_name)" && log "node $(node_name) uncordoned" \
    || log "kubectl unavailable/failed, uncordon manually"
  systemctl start gpu_exporter 2>/dev/null \
    && log "gpu_exporter started" || log "gpu_exporter absent, skip"
  if [ "$PLUGIN_MODE" = "official" ]; then
    log "方式一（官方插件）请重装: kubectl apply -f ack-ppu-device-plugin-ds.yaml"
  fi
  log "restore done."
}

# ---------------------------------------------------------------------------
[ $# -ge 1 ] || usage
cmd="$1"; shift
case "$cmd" in
  drain)        cmd_drain "$@" ;;
  enable)       cmd_enable "$@" ;;
  disable)      cmd_disable "$@" ;;
  verify)       cmd_verify "$@" ;;
  recreate-mig) cmd_recreate_mig "$@" ;;
  restore)      cmd_restore "$@" ;;
  *)       usage ;;
esac
