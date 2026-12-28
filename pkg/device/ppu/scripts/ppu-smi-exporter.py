#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""ppu-smi-exporter: 810E ZW810E PPU Prometheus exporter（ppu-smi 数据源版）.

v2（2026-12-21）：指标族扩展至官方 ack-ppu-exporter 覆盖面并超出
（单套部署替代官方，实测依据见 DEPLOY.md §C.13）：
  - csv 快变层（15s TTL）：显存温度/功耗上限/SM 时钟/PCIe Gen+Width/
    PCIe Tx/Rx 吞吐/显存带宽利用率
  - -q 慢变层（60s TTL）：MEM 时钟/DRAM ECC（Volatile+Aggregate）/
    行重映射/退役页/Clocks Throttle Reasons，按 UUID 关联 csv 卡
  - 分配层（60s TTL，kubectl 可选）：node annotation
    alibabacloud.com/ppu-mig-layout / ppu-mig-applied-config（自研
    plugin annotator 同源）+ 全集群 pod annotation
    hami.io/ppu-devices-allocated → 设备分配维度（官方
    allocated_num_devices 等价能力）

数据面（实测 2026-12-21，driver 2.1.1-rbd / HGGC 13.0 / ppu-smi 1.22）：
  csv 有效字段：temperature.gpu/memory, power.draw/limit,
    utilization.gpu/memory, memory.total/used, clocks.current.sm,
    pcie.link.gen.current, pcie.link.width.current,
    pcie.throughput.tx/rx（clocks.current.mem 无效 → 走 -q）
  MIG：-L（实例 UUID/profile/Device 序号）；MIG 卡整卡
    utilization=N/A（驱动不暴露 per-GI util）。

指标（Prometheus 文本，/metrics）：
  ppu_up / ppu_card_count / ppu_driver_info / ppu_card_info
  ppu_card_temperature_celsius / ppu_card_memory_temperature_celsius
  ppu_card_power_watts / ppu_card_power_limit_watts
  ppu_card_utilization_percent / ppu_card_memory_utilization_percent
  ppu_card_memory_used_mib / ppu_card_memory_total_mib
  ppu_card_sm_clock_mhz / ppu_card_mem_clock_mhz
  ppu_card_pcie_link_gen / ppu_card_pcie_link_width
  ppu_card_pcie_tx_kbps / ppu_card_pcie_rx_kbps
  ppu_card_ecc_dram_correctable_volatile / _uncorrectable_volatile
  ppu_card_ecc_dram_correctable_aggregate / _uncorrectable_aggregate
  ppu_card_remapped_rows_correctable / _uncorrectable
  ppu_card_row_remap_failed
  ppu_card_retired_pages_single_bit / _double_bit
  ppu_card_clocks_throttle{reason}            1=active
  ppu_mig_instance_count{index} / ppu_mig_instance_info{...}
  ppu_layout_device_info{device,card,numa,spec,gi}   （分配层）
  ppu_applied_config_devices{resource}               （分配层）
  ppu_device_allocated{device,resource,pod,namespace}（分配层）
用法：
  ppu-smi-exporter.py [--port 9402] [--ttl 15] [--slow-ttl 60]
                      [--ppu-smi ...] [--kubeconfig ...] [--node-name ...]
  curl localhost:9402/metrics
部署：默认由 kube-system/ppu-smi-exporter-ds DaemonSet 以 nsenter 宿主
python3 运行（v2.11.0-ppu.2，见 examples/ppu/ppu-smi-exporter-ds.yaml）；
旧版 systemd ppu-smi-exporter.service 仅存量迁移参考。
"""
import argparse
import csv
import io
import json
import re
import shutil
import socket
import subprocess
import sys
import threading
import time
import socketserver
from http.server import BaseHTTPRequestHandler, HTTPServer

try:
    from http.server import ThreadingHTTPServer  # py>=3.7
except ImportError:  # 810E 系统 python3.6 无此类
    class ThreadingHTTPServer(socketserver.ThreadingMixIn, HTTPServer):
        """py3.6 fallback：threaded HTTP server。"""
        daemon_threads = True

DEFAULT_PPU_SMI = "/opt/pg1/ppu-smi/bin/ppu-smi"
DEFAULT_KUBECONFIG = "/etc/kubernetes/admin.conf"
CARD_FIELDS = [
    "index", "name", "uuid", "temperature.gpu", "temperature.memory",
    "power.draw", "power.limit", "utilization.gpu", "utilization.memory",
    "memory.total", "memory.used", "clocks.current.sm",
    "pcie.link.gen.current", "pcie.link.width.current",
    "pcie.throughput.tx", "pcie.throughput.rx",
]

# -q 分段头（无缩进）：PPU 00000000:A8:00.0
Q_SECTION = re.compile(r"^PPU\s+([0-9A-Fa-f:.]+)\s*$")


def log(msg):
    sys.stderr.write("ppu-smi-exporter: %s\n" % msg)
    sys.stderr.flush()


def run_cmd(cmd, timeout=25):
    """跑子命令，返回 (rc, stdout)。失败返回 (rc, '')。"""
    try:
        p = subprocess.run(cmd,
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                           universal_newlines=True, timeout=timeout)
        return p.returncode, p.stdout or ""
    except Exception as exc:  # noqa: BLE001
        log("%s failed: %s" % (cmd[0], exc))
        return 1, ""


def run_smi(ppu_smi, args, timeout=25):
    return run_cmd([ppu_smi] + args, timeout=timeout)


def parse_cards(ppu_smi):
    """--query-ppu CSV → 卡列表（dict）。[N/A] 值原样保留由调用方处理。"""
    rc, out = run_smi(ppu_smi, [
        "--query-ppu=" + ",".join(CARD_FIELDS),
        "--format=csv,noheader,nounits",
    ])
    if rc != 0:
        return []
    cards = []
    for row in csv.reader(io.StringIO(out)):
        if len(row) != len(CARD_FIELDS):
            continue
        cards.append(dict(zip(CARD_FIELDS, [c.strip() for c in row])))
    return cards


def parse_mig_structure(ppu_smi):
    """-L → {卡index: [MIG 实例行 dict]}。

    -L 输出（实测）：
      PPU 0: PPU-ZW810E (UUID: GPU-xxx)
          MIG 28u.4g48gb, Device 0 (UUID: MIG-xxx)
    """
    rc, out = run_smi(ppu_smi, ["-L"])
    if rc != 0:
        return {}
    migs = {}
    cur = None
    for line in out.splitlines():
        m = re.match(r"\s*PPU\s+(\d+):\s+(\S+)\s+\(UUID:\s+(GPU-[0-9a-f-]+)\)", line)
        if m:
            cur = int(m.group(1))
            migs.setdefault(cur, [])
            continue
        m = re.match(r"\s*MIG\s+(\S+),\s+Device\s+(\d+)\s+\(UUID:\s+(MIG-[0-9a-f-]+)\)", line)
        if m and cur is not None:
            migs[cur].append({
                "profile": m.group(1), "device": m.group(2), "uuid": m.group(3),
            })
    return migs


def _grab(pattern, text, group=1):
    m = re.search(pattern, text)
    return m.group(group).strip() if m else None


def parse_detail(ppu_smi):
    """-q 全卡慢变字段 → {uuid: {field: value}}。

    按 "PPU <pci-bus>" 无缩进行分段，段内抓 PPU UUID 作 key（与 csv
    uuid 关联），字段：mem_clock/ecc_*/remapped_*/retired_*/throttle。
    """
    rc, out = run_smi(ppu_smi, ["-q"], timeout=60)
    if rc != 0:
        return {}
    details = {}
    sections = []  # [(pci, [lines])]
    for line in out.splitlines():
        if Q_SECTION.match(line):
            sections.append((line.split()[1], []))
        elif sections:
            sections[-1][1].append(line)
    for _pci, lines in sections:
        seg = "\n".join(lines)
        uuid = _grab(r"PPU UUID\s*:\s*(GPU-[0-9a-f-]+)", seg)
        if not uuid:
            continue
        d = {}
        # Clocks 段：CU/Memory/Video MHz（取首个 Clocks 段，Applications 前）
        m = re.search(r"Clocks\s*\n\s+CU\s*:\s*(\d+)\s*MHz\s*\n\s+Memory\s*:\s*(\d+)\s*MHz", seg)
        if m:
            d["mem_clock"] = float(m.group(2))
        # ECC：Volatile 段在前，Aggregate 在后，各取 DRAM 两值
        ecc_pairs = re.findall(r"DRAM Correctable\s*:\s*(\d+)\s*\n\s*DRAM Uncorrectable\s*:\s*(\d+)", seg)
        if len(ecc_pairs) >= 1:
            d["ecc_corr_volatile"] = float(ecc_pairs[0][0])
            d["ecc_uncorr_volatile"] = float(ecc_pairs[0][1])
        if len(ecc_pairs) >= 2:
            d["ecc_corr_aggregate"] = float(ecc_pairs[1][0])
            d["ecc_uncorr_aggregate"] = float(ecc_pairs[1][1])
        # Remapped Rows
        v = _grab(r"Correctable Error\s*:\s*(\d+)", seg)
        if v is not None:
            d["remapped_correctable"] = float(v)
        v = _grab(r"Uncorrectable Error\s*:\s*(\d+)", seg)
        if v is not None:
            d["remapped_uncorrectable"] = float(v)
        m = re.search(r"Remapping Failure Occurred\s*:\s*(\S+)", seg)
        if m:
            d["row_remap_failed"] = 1.0 if m.group(1) == "Yes" else 0.0
        # Retired Pages
        v = _grab(r"Single Bit ECC\s*:\s*(\d+)", seg)
        if v is not None:
            d["retired_single_bit"] = float(v)
        v = _grab(r"Double Bit ECC\s*:\s*(\d+)", seg)
        if v is not None:
            d["retired_double_bit"] = float(v)
        # Clocks Throttle Reasons 段（name : Active/Not Active）
        throttles = {}
        in_throttle = False
        for tl in lines:
            m = re.match(r"\s+([A-Za-z ]+?)\s*:\s*(Active|Not Active)\s*$", tl)
            if m:
                reason = re.sub(r"\s+", "_", m.group(1).strip()).lower()
                throttles[reason] = 1.0 if m.group(2) == "Active" else 0.0
            elif re.match(r"\s+Clocks Throttle Reasons\s*$", tl):
                in_throttle = True
                continue
            elif in_throttle and not m and tl.strip() and not re.match(r"\s{8,}", tl):
                in_throttle = False
        if throttles:
            d["throttles"] = throttles
        details[uuid] = d
    return details


def parse_driver_info(ppu_smi):
    """-q header 抓 driver/hggc/sdk 版本（稳定源，实测恒定）。"""
    rc, out = run_smi(ppu_smi, ["-q", "-i", "0"])
    if rc != 0:
        return {}
    info = {}
    m = re.search(r"Driver Version\s*:\s*(\S+)", out)
    if m:
        info["driver"] = m.group(1)
    m = re.search(r"HGGC Version\s*:\s*(\S+)", out)
    if m:
        info["hggc"] = m.group(1)
    m = re.search(r"SDK Version\s*:\s*(\S+)", out)
    if m:
        info["sdk"] = m.group(1)
    return info


def parse_allocations(kubectl, kubeconfig, node_name):
    """kubectl 可选层 → (layout_devices, applied_config, allocated)。

    - node annotation alibabacloud.com/ppu-mig-layout：设备清单 JSON
    - node annotation alibabacloud.com/ppu-mig-applied-config："ppu=14,..."
    - 全集群 pod annotation hami.io/ppu-devices-allocated：
      "node-ppu-28u.4g48gb-3,ppu-28u.4g48gb,0,0:;..."
    kubectl 缺失/失败一律降级为空（不影响其余指标）。
    """
    layout_devices, applied_config, allocated = [], [], []
    if not kubectl:
        return layout_devices, applied_config, allocated

    def kubectl_json(args):
        rc, out = run_cmd([kubectl, "--kubeconfig", kubeconfig] + args, timeout=30)
        if rc != 0:
            return None
        try:
            return json.loads(out)
        except ValueError:
            return None

    if not node_name:
        node_name = _grab(r"(\S+)",
                          run_cmd([kubectl, "--kubeconfig", kubeconfig,
                                   "get", "nodes", "-o", "name"],
                                  timeout=30)[1] or "") or ""
        node_name = node_name.replace("node/", "") if node_name else ""
    if node_name:
        node = kubectl_json(["get", "node", node_name, "-o", "json"])
        if node:
            ann = node.get("metadata", {}).get("annotations", {})
            raw = ann.get("alibabacloud.com/ppu-mig-layout")
            if raw:
                try:
                    for dev in json.loads(raw).get("devices", []):
                        layout_devices.append(dev)
                except ValueError:
                    pass
            cfg = ann.get("alibabacloud.com/ppu-mig-applied-config")
            if cfg:
                for item in cfg.split(","):
                    if "=" in item:
                        res, cnt = item.split("=", 1)
                        applied_config.append((res.strip(), cnt.strip()))
    # 多节点：只读本节点 pod（field-selector），避免跨节点重复计数
    pods_args = ["get", "pods", "-A", "-o", "json"]
    if node_name:
        pods_args = ["get", "pods", "-A",
                     "--field-selector", "spec.nodeName=" + node_name,
                     "-o", "json"]
    pods = kubectl_json(pods_args)
    if pods:
        for pod in pods.get("items", []):
            ann = pod.get("metadata", {}).get("annotations", {})
            raw = ann.get("hami.io/ppu-devices-allocated")
            if not raw:
                continue
            ns = pod["metadata"].get("namespace", "default")
            name = pod["metadata"]["name"]
            for entry in raw.rstrip(";").split(";"):
                parts = entry.split(",")
                if len(parts) >= 2 and parts[0]:
                    # 完整 id 形如 <node>-ppu-28u.4g48gb-3，剥节点前缀
                    try:
                        dev_id = parts[0].split("-", 1)[1]
                    except IndexError:
                        dev_id = parts[0]
                    allocated.append({
                        "device": dev_id, "resource": parts[1],
                        "pod": name, "namespace": ns,
                    })
    return layout_devices, applied_config, allocated


def num(value):
    """'[N/A]'/'N/A'/'--' → None；其余 float。"""
    v = (value or "").strip().strip("[]")
    if v in ("N/A", "", "--", "Not Found"):
        return None
    try:
        return float(v)
    except ValueError:
        return None


def render_metrics(cards, migs, driver, detail, alloc, up):
    lines = []

    def emit(name, labels, value):
        label = ",".join("%s=\"%s\"" % (k, v) for k, v in sorted(labels.items()))
        lines.append("%s{%s} %s" % (name, label, value) if label else "%s %s" % (name, value))

    def help_type(name, help_text):
        lines.append("# HELP %s %s" % (name, help_text))
        lines.append("# TYPE %s gauge" % name)

    help_type("ppu_up", "ppu-smi collection health (1=ok)")
    emit("ppu_up", {}, 1 if up else 0)
    help_type("ppu_card_count", "number of PPUs attached")
    emit("ppu_card_count", {}, len(cards))

    if driver:
        help_type("ppu_driver_info", "driver/hggc build info")
        emit("ppu_driver_info", driver, 1)

    help_type("ppu_card_info", "card static info (index,uuid,name,mig_mode)")
    help_type("ppu_card_temperature_celsius", "card temperature (C)")
    help_type("ppu_card_memory_temperature_celsius", "memory temperature (C)")
    help_type("ppu_card_power_watts", "card power draw (W)")
    help_type("ppu_card_power_limit_watts", "enforced power limit (W)")
    help_type("ppu_card_utilization_percent", "card utilization (0-100); MIG cards report N/A and are omitted")
    help_type("ppu_card_memory_utilization_percent", "memory bandwidth utilization (0-100), N/A omitted")
    help_type("ppu_card_memory_used_mib", "memory used (MiB)")
    help_type("ppu_card_memory_total_mib", "memory total (MiB)")
    help_type("ppu_card_sm_clock_mhz", "SM/CU clock (MHz)")
    help_type("ppu_card_mem_clock_mhz", "memory clock (MHz, from ppu-smi -q)")
    help_type("ppu_card_pcie_link_gen", "PCIe link generation (current)")
    help_type("ppu_card_pcie_link_width", "PCIe link width (current)")
    help_type("ppu_card_pcie_tx_kbps", "PCIe Tx throughput (KB/s)")
    help_type("ppu_card_pcie_rx_kbps", "PCIe Rx throughput (KB/s)")
    help_type("ppu_card_ecc_dram_correctable_volatile", "volatile DRAM ECC correctable errors")
    help_type("ppu_card_ecc_dram_uncorrectable_volatile", "volatile DRAM ECC uncorrectable errors")
    help_type("ppu_card_ecc_dram_correctable_aggregate", "aggregate DRAM ECC correctable errors")
    help_type("ppu_card_ecc_dram_uncorrectable_aggregate", "aggregate DRAM ECC uncorrectable errors")
    help_type("ppu_card_remapped_rows_correctable", "remapped rows due to correctable errors")
    help_type("ppu_card_remapped_rows_uncorrectable", "remapped rows due to uncorrectable errors")
    help_type("ppu_card_row_remap_failed", "row remapping failure occurred (1=yes)")
    help_type("ppu_card_retired_pages_single_bit", "retired pages (single bit ECC)")
    help_type("ppu_card_retired_pages_double_bit", "retired pages (double bit ECC)")
    help_type("ppu_card_clocks_throttle", "clocks throttle reason active (1=active)")

    for c in cards:
        base = {"index": c["index"], "uuid": c["uuid"], "name": c["name"]}
        mig_on = "1" if migs.get(int(float(c["index"]))) else "0"
        emit("ppu_card_info", dict(base, mig_mode=mig_on), 1)
        pairs = [
            ("ppu_card_temperature_celsius", "temperature.gpu"),
            ("ppu_card_memory_temperature_celsius", "temperature.memory"),
            ("ppu_card_power_watts", "power.draw"),
            ("ppu_card_power_limit_watts", "power.limit"),
            ("ppu_card_utilization_percent", "utilization.gpu"),
            ("ppu_card_memory_utilization_percent", "utilization.memory"),
            ("ppu_card_memory_used_mib", "memory.used"),
            ("ppu_card_memory_total_mib", "memory.total"),
            ("ppu_card_sm_clock_mhz", "clocks.current.sm"),
            ("ppu_card_pcie_link_gen", "pcie.link.gen.current"),
            ("ppu_card_pcie_link_width", "pcie.link.width.current"),
            ("ppu_card_pcie_tx_kbps", "pcie.throughput.tx"),
            ("ppu_card_pcie_rx_kbps", "pcie.throughput.rx"),
        ]
        for metric, field in pairs:
            v = num(c.get(field))
            if v is not None:
                emit(metric, base, v)
        d = detail.get(c["uuid"], {})
        for key in ("mem_clock", "ecc_corr_volatile", "ecc_uncorr_volatile",
                    "ecc_corr_aggregate", "ecc_uncorr_aggregate",
                    "remapped_correctable", "remapped_uncorrectable",
                    "row_remap_failed", "retired_single_bit", "retired_double_bit"):
            if key in d:
                emit("ppu_card_%s" % _SLOW_METRIC_NAMES[key], base, d[key])
        for reason, active in sorted(d.get("throttles", {}).items()):
            emit("ppu_card_clocks_throttle", dict(base, reason=reason), active)

    help_type("ppu_mig_instance_count", "MIG instances on card")
    for idx, insts in sorted(migs.items()):
        if insts:
            emit("ppu_mig_instance_count", {"index": str(idx)}, len(insts))
    help_type("ppu_mig_instance_info", "MIG instance (card,profile,uuid,device)")
    for idx, insts in sorted(migs.items()):
        for inst in insts:
            emit("ppu_mig_instance_info", {
                "card": str(idx), "profile": inst["profile"],
                "uuid": inst["uuid"], "device": inst["device"],
            }, 1)

    layout_devices, applied_config, allocated = alloc
    if layout_devices:
        help_type("ppu_layout_device_info", "node layout device (from plugin annotator)")
        for dev in layout_devices:
            labels = {
                "device": str(dev.get("id", "")), "card": str(dev.get("card", "")),
                "numa": str(dev.get("numa", "")), "spec": str(dev.get("spec", "")),
            }
            if "gi" in dev:
                labels["gi"] = str(dev["gi"])
            emit("ppu_layout_device_info", labels, 1)
    if applied_config:
        help_type("ppu_applied_config_devices", "applied MIG config device count per resource")
        for res, cnt in applied_config:
            try:
                emit("ppu_applied_config_devices", {"resource": res}, float(cnt))
            except ValueError:
                pass
    if allocated:
        help_type("ppu_device_allocated", "device allocated to pod (from hami.io pod annotation)")
        for a in allocated:
            emit("ppu_device_allocated", a, 1)
    return "\n".join(lines) + "\n"


_SLOW_METRIC_NAMES = {
    "mem_clock": "mem_clock_mhz",
    "ecc_corr_volatile": "ecc_dram_correctable_volatile",
    "ecc_uncorr_volatile": "ecc_dram_uncorrectable_volatile",
    "ecc_corr_aggregate": "ecc_dram_correctable_aggregate",
    "ecc_uncorr_aggregate": "ecc_dram_uncorrectable_aggregate",
    "remapped_correctable": "remapped_rows_correctable",
    "remapped_uncorrectable": "remapped_rows_uncorrectable",
    "row_remap_failed": "row_remap_failed",
    "retired_single_bit": "retired_pages_single_bit",
    "retired_double_bit": "retired_pages_double_bit",
}


class Collector:
    """TTL 缓存采集：快变（csv）/慢变（-q）/分配（kubectl）三层独立 TTL。"""

    def __init__(self, ppu_smi, ttl, slow_ttl, kubectl, kubeconfig, node_name):
        self.ppu_smi = ppu_smi
        self.ttl = ttl
        self.slow_ttl = slow_ttl
        self.kubectl = kubectl
        self.kubeconfig = kubeconfig
        self.node_name = node_name
        self.lock = threading.Lock()
        self.expiry = 0
        self.slow_expiry = 0
        self.body = ""
        self.up = False

    def snapshot(self, force=False):
        with self.lock:
            now = time.time()
            refresh_fast = force or now >= self.expiry
            refresh_slow = force or now >= self.slow_expiry
            if refresh_fast or refresh_slow:
                if refresh_fast:
                    cards = parse_cards(self.ppu_smi)
                    up = bool(cards)
                    migs = parse_mig_structure(self.ppu_smi) if up else {}
                    driver = parse_driver_info(self.ppu_smi) if up else {}
                    self._fast = (cards, migs, driver, up)
                    self.expiry = now + self.ttl
                    log("fast collected: cards=%d mig_cards=%d up=%s"
                        % (len(cards), sum(1 for v in migs.values() if v), up))
                if refresh_slow:
                    cards = self._fast[0] if hasattr(self, "_fast") else []
                    detail = parse_detail(self.ppu_smi) if cards else {}
                    alloc = parse_allocations(self.kubectl, self.kubeconfig,
                                              self.node_name) if cards else ([], [], [])
                    self._slow = (detail, alloc)
                    self.slow_expiry = now + self.slow_ttl
                    log("slow collected: detail_cards=%d layout=%d allocated=%d"
                        % (len(detail), len(alloc[0]), len(alloc[2])))
                cards, migs, driver, up = self._fast
                detail, alloc = self._slow
                self.body = render_metrics(cards, migs, driver, detail, alloc, up)
                self.up = up
            return self.body


def make_handler(collector):
    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path == "/metrics":
                body = collector.snapshot().encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type",
                                 "text/plain; version=0.0.4; charset=utf-8")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
            elif self.path == "/healthz":
                body = b"ok\n" if collector.up else b"degraded\n"
                self.send_response(200 if collector.up else 503)
                self.send_header("Content-Type", "text/plain")
                self.end_headers()
                self.wfile.write(body)
            else:
                self.send_response(404)
                self.end_headers()

        def log_message(self, fmt, *args):  # 静默访问日志
            pass

    return Handler


def main():
    ap = argparse.ArgumentParser(description="810E PPU Prometheus exporter (ppu-smi source)")
    ap.add_argument("--port", type=int, default=9402)
    ap.add_argument("--ttl", type=int, default=15,
                    help="fast layer cache TTL seconds (csv query, default 15)")
    ap.add_argument("--slow-ttl", type=int, default=60,
                    help="slow layer cache TTL seconds (-q + kubectl, default 60)")
    ap.add_argument("--ppu-smi", default=DEFAULT_PPU_SMI)
    ap.add_argument("--kubeconfig", default=DEFAULT_KUBECONFIG,
                    help="kubeconfig for allocation metrics (empty to disable)")
    ap.add_argument("--node-name", default=socket.gethostname().strip(),
                    help="node name for annotations; empty = auto detect via API")
    args = ap.parse_args()

    kubectl = shutil.which("kubectl") if args.kubeconfig else None
    collector = Collector(args.ppu_smi, args.ttl, args.slow_ttl,
                          kubectl, args.kubeconfig, args.node_name)
    collector.snapshot(force=True)  # 启动即验证采集

    server = ThreadingHTTPServer(("0.0.0.0", args.port), make_handler(collector))
    log("listening on :%d (ttl=%ds slow_ttl=%ds ppu-smi=%s kubectl=%s)"
        % (args.port, args.ttl, args.slow_ttl, args.ppu_smi, kubectl or "disabled"))
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
