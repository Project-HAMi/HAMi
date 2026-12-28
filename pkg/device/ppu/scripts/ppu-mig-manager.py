#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""ppu-mig-manager — annotation 驱动的 MIG 重切分 watcher（810E 版 MIG Manager）。

对齐 NVIDIA GPU Operator MIG Manager 的形态：运维/上层只改一个
annotation，manager 自动 reconcile（planner 算最小变更集 →
ppu-mig-ctl 执行 drain/disable/enable/verify/restore 全链）。

annotations（kubectl annotate --overwrite）:
  alibabacloud.com/ppu-mig-config          目标（planner demand 语法）
  alibabacloud.com/ppu-mig-state           disabled|applying|success[:shortage=N]|error:<msg>
  alibabacloud.com/ppu-mig-applied-config  已成功应用的目标值

用法:
  ppu-mig-manager.py --node <node> [--interval 30] [--once] [--dry-run]
  ppu-mig-manager.py --self-test

reconcile 状态机（每个 interval）:
  1. config 缺失/disabled → state=disabled，跳过
  2. state=applying → 跳过（本进程单线程同步执行；启动时清理残留）
  3. state=error → 跳过（人工 `kubectl annotate node <node>
     alibabacloud.com/ppu-mig-state-` 删除后重试）
  4. config == applied-config 且 state=success → 已达成，跳过
  5. 其余 → planner 算变更集：
     无变更 → 直接写 applied+success
     有变更 → state=applying → drain → disable(回收) → enable(新切)
     → verify → restore → applied=config, state=success
     失败 → state=error:<msg>（restore 兜底 uncordon）

安全约束:
  - 变更期间整节点 cordon（drain 语义），执行链同步，无重入
  - manager 崩溃 → K8s DaemonSet（或旧版 systemd）自动拉起 → 清理
    applying 残留 → 按现状重算变更集继续（reconcile 幂等自愈）
  - 需求有缺口时继续执行最优可达布局，state 标注 shortage=N
"""

import argparse
import importlib.util
import json
import os
import re
import subprocess
import sys
import time

BASE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    'planner', os.path.join(BASE, 'ppu-mig-planner.py'))
planner = importlib.util.module_from_spec(_spec)
if _spec.loader is None:
    raise SystemExit('ppu-mig-planner.py not found in %s' % BASE)
_spec.loader.exec_module(planner)

CONFIG_KEY = 'alibabacloud.com/ppu-mig-config'
STATE_KEY = 'alibabacloud.com/ppu-mig-state'
APPLIED_KEY = 'alibabacloud.com/ppu-mig-applied-config'
ALLOC_ANNO = 'hami.io/ppu-devices-to-allocate'
PROFILE_LABEL = 'alibabacloud.com/ppu-mig-config-profile'
CONFIGMAP_NS = 'kube-system'
CONFIGMAP_NAME = 'ppu-mig-config'
CTL = os.path.join(BASE, 'ppu-mig-ctl.sh')
CARDS = 16


def kubectl(*args, check=True, timeout=120):
    cmd = ['kubectl'] + list(args)
    # PIPE 风格兼容远端 python3.6（capture_output/text 需 3.7+）
    r = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                       universal_newlines=True, timeout=timeout)
    if check and r.returncode != 0:
        raise RuntimeError('kubectl %s failed: %s' % (
            ' '.join(args), r.stderr.strip()[:300]))
    return r.stdout


def get_anno(node, key):
    jp = '{.metadata.annotations.' + key.replace('.', '\\.') + '}'
    out = kubectl('get', 'node', node, '-o', 'jsonpath=' + jp, check=False).strip()
    return out if out else None


def get_label(node, key):
    jp = '{.metadata.labels.' + key.replace('.', '\\.') + '}'
    out = kubectl('get', 'node', node, '-o', 'jsonpath=' + jp, check=False).strip()
    return out if out else None


def read_config(node):
    """配置来源（优先级）：node annotation（直接需求串，调试/直配）
    > node label + ConfigMap 档位（多节点集群级统一管理）> None。

    label 打了但 ConfigMap/档位缺失 → 显式 RuntimeError（写入
    state=error），不能静默 disabled——打了 label 没效果是最坏情况。
    返回 (需求串 or None, 来源描述 or None)。
    """
    anno = get_anno(node, CONFIG_KEY)
    if anno:
        return anno, 'annotation'
    profile = get_label(node, PROFILE_LABEL)
    if not profile:
        return None, None
    out = kubectl('-n', CONFIGMAP_NS, 'get', 'cm', CONFIGMAP_NAME,
                  '-o', 'json', check=False).strip()
    try:
        data = (json.loads(out).get('data') or {}) if out else {}
    except ValueError:
        data = {}
    if profile not in data:
        raise RuntimeError('profile %r not found in ConfigMap %s/%s'
                           % (profile, CONFIGMAP_NS, CONFIGMAP_NAME))
    return data[profile], 'profile:%s' % profile


def set_anno(node, key, value):
    kubectl('annotate', 'node', node, '%s=%s' % (key, value), '--overwrite')


def log(msg):
    print('[manager] %s' % msg, flush=True)


def run_ctl(*args, timeout=900):
    cmd = ['bash', CTL] + [str(a) for a in args]
    log('$ %s' % ' '.join(cmd))
    r = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                       universal_newlines=True, timeout=timeout)
    out = (r.stdout + r.stderr).strip()
    if out:
        for line in out.splitlines():
            log('  | %s' % line)
    if r.returncode != 0:
        raise RuntimeError('ppu-mig-ctl %s failed (rc=%d)' % (
            ' '.join(str(a) for a in args), r.returncode))
    return out


def change_cards(add4, add8, del4, del8):
    return sorted(set(add4) | set(add8) | set(del4) | set(del8))


def layout_card_order(node):
    """布局注解 → {spec: [card per alloc idx]}（声明序，与 device.go
    GetNodeDevices 的 CustomInfo 填充同一对齐：UUID <node>-<spec>-<idx>
    的 idx 对应 bySpec[spec] 第 idx 项）。"""
    raw = kubectl('get', 'node', node,
                  '-o', 'jsonpath={.metadata.annotations.alibabacloud'
                  '\\.com/ppu-mig-layout}', check=False).strip()
    if not raw:
        return {}
    try:
        layout = json.loads(raw)
    except ValueError:
        return {}
    order = {}
    for d in layout.get('devices') or []:
        if d.get('spec') and d.get('card') is not None:
            order.setdefault(d['spec'], []).append(d['card'])
    return order


def parse_alloc_cards(alloc, order):
    """解析 hami.io/ppu-devices-to-allocate → 该 Pod 占用的卡集合。

    值格式（EncodePodSingleDevice）："<uuid>,<type>,<mem>,<cores>;"。
    长 spec 先匹配避免 ppu-28u.* 被整卡分支截断；注解缺失/越界安全跳过
    （与调度侧同语义：漂移实例不挂卡号）。
    """
    cards = set()
    for m in re.finditer(r'(ppu-64u\.8g96gb|ppu-28u\.4g48gb|ppu)-(\d+),',
                         alloc or ''):
        spec, idx = m.group(1), int(m.group(2))
        lst = order.get(spec) or []
        if idx < len(lst):
            cards.add(lst[idx])
    return cards


def pods_on_cards(node, cards):
    """返回占用目标卡的 Pod：[(ns, name, alloc, hit_cards)]。"""
    order = layout_card_order(node)
    if not order:
        return []
    data = json.loads(kubectl('get', 'pods', '-A', '-o', 'json', check=False))
    hits = []
    for pod in data.get('items') or []:
        meta = pod.get('metadata') or {}
        alloc = (meta.get('annotations') or {}).get(ALLOC_ANNO)
        if not alloc:
            continue
        # 多节点：只匹配本节点 Pod。他节点 Pod 的 alloc 卡号与
        # 本节点目标卡号重叠时会误判"占用目标卡"（双节点实测：
        # node2 manager 误驱逐 810E 卡 1 上的整卡 Pod）。
        if (pod.get('spec') or {}).get('nodeName') != node:
            continue
        hit = parse_alloc_cards(alloc, order) & set(cards)
        if hit:
            hits.append((meta.get('namespace'), meta.get('name'),
                         alloc, sorted(hit)))
    return hits


def evict_pods(node, cards):
    """驱逐占用目标卡的 Pod（NVIDIA MIG Manager 同款语义：重配置
    节点的 GPU 工作负载预期被驱逐）。返回驱逐数。"""
    hits = pods_on_cards(node, cards)
    for ns, name, alloc, hit in hits:
        log('evicting pod %s/%s on cards %s (devices: %s)'
            % (ns, name, hit, alloc[:140]))
        kubectl('delete', 'pod', '-n', ns, name, '--ignore-not-found',
                timeout=180)
    return len(hits)


def restart_legacy_device_plugin():
    """仅存量 systemd 形态需要重启 plugin（Pod/DS 形态由枚举周期自动
    收敛，且 verify 已等齐 allocatable）。返回是否执行了 systemctl。"""
    try:
        active = subprocess.run(
            ['systemctl', 'is-active', 'ppu-mig-device-plugin'],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            universal_newlines=True, timeout=30)
    except Exception:
        return False
    if active.returncode != 0:
        return False
    subprocess.run(['systemctl', 'restart', 'ppu-mig-device-plugin'],
                   check=True, timeout=120)
    return True


def apply_changes(node, add4, add8, del4, del8):
    cards = change_cards(add4, add8, del4, del8)
    # 先 cordon 挡新 Pod，再驱逐占用目标卡的业务 Pod，最后 drain
    # （幂等：cordon 已做、停 exporter、fd 此时已释放）。
    kubectl('cordon', node)
    try:
        evicted = evict_pods(node, cards)
        if evicted:
            log('evicted %d pod(s) holding target cards' % evicted)
        run_ctl('drain', *cards)
        for c in del4 + del8:
            run_ctl('disable', c)
        for c in add4:
            run_ctl('enable', c, '4g48gb,4g48gb')
        for c in add8:
            run_ctl('enable', c, '8g96gb')
        run_ctl('verify', '--timeout', 360)
        # verify 已确认 annotation/allocatable 与 ppu-smi 三方收敛（Pod/DS
        # 形态下新 plugin 枚举周期自动增发 MIG 资源，2026-12-25 实测）。
        # 旧版 systemd 形态（单元 active）继续保持 restart 兜底；Pod 模式
        # 不再调用 systemctl（unit 已退役，调用会必然失败）。
        if restart_legacy_device_plugin():
            log('legacy systemd plugin restarted')
        else:
            log('pod/ds device plugin: rely on enumerate loop (verify converged)')
    finally:
        run_ctl('restore')


def reconcile(node, dry_run=False):
    try:
        config, source = read_config(node)
    except RuntimeError as e:
        set_anno(node, STATE_KEY, 'error:%s' % str(e)[:140])
        return 'failed:%s' % e
    state = get_anno(node, STATE_KEY)
    if not config or config == 'disabled':
        if state not in (None, 'disabled'):
            set_anno(node, STATE_KEY, 'disabled')
            log('config removed/disabled -> state=disabled')
        return 'disabled'
    if state == 'applying':
        return 'skip-applying'
    if state and state.startswith('error'):
        return 'skip-error (retry: kubectl annotate node %s %s-)' % (node, STATE_KEY)
    applied = get_anno(node, APPLIED_KEY)
    if config == applied and state and state.startswith('success'):
        return 'idle'

    demand = planner.parse_demand(config)
    plan, key = planner.solve(demand, CARDS)
    _, m4, m8, whole = planner.read_current(node)
    add4, add8, del4, del8 = planner.plan_changes(plan, m4, m8, whole)
    log('config=%r source=%s plan=%s shortage=%d waste=%d'
        % (config, source, plan, key[0], key[1]))
    log('current: m4=%s m8=%s whole=%s' % (sorted(m4), sorted(m8), sorted(whole)))
    if not (add4 or add8 or del4 or del8):
        set_anno(node, APPLIED_KEY, config)
        set_anno(node, STATE_KEY, 'success')
        log('no changes needed -> applied+success')
        return 'already-satisfied'
    log('changes: add4=%s add8=%s del4=%s del8=%s' % (add4, add8, del4, del8))
    if dry_run:
        return 'dry-run'
    if key[0] > 0:
        log('!! demand shortage=%d, applying best-effort layout' % key[0])
    set_anno(node, STATE_KEY, 'applying')
    try:
        apply_changes(node, add4, add8, del4, del8)
        set_anno(node, APPLIED_KEY, config)
        set_anno(node, STATE_KEY,
                 'success' if key[0] == 0 else 'success:shortage=%d' % key[0])
        log('applied config=%r (source=%s)' % (config, source))
        return 'applied'
    except Exception as e:
        msg = str(e).replace('\n', ' ')[:160]
        set_anno(node, STATE_KEY, 'error:%s' % msg)
        log('FAILED: %s' % msg)
        return 'failed:%s' % msg


def system_active(unit):
    r = subprocess.run(['systemctl', 'is-active', unit], stdout=subprocess.PIPE,
                       stderr=subprocess.PIPE, universal_newlines=True, timeout=30)
    return r.returncode == 0


def recover_interrupted(node):
    """启动自愈：上次硬中断（stop/kill/OOM）时 restore 没跑，
    检测 cordon/exporter 残留并兜底恢复。ppu-mig-ctl restore 幂等。"""
    if get_anno(node, STATE_KEY) != 'applying':
        return
    set_anno(node, STATE_KEY, 'error:stale-applying (recovered by restart)')
    log('cleared stale applying state from previous run')
    try:
        unsched = kubectl('get', 'node', node,
                          '-o', 'jsonpath={.spec.unschedulable}', check=False).strip()
        exporter = system_active('gpu_exporter')
        if unsched == 'true' or not exporter:
            log('interrupted apply detected (cordoned=%s exporter=%s), running restore'
                % (unsched, exporter))
            run_ctl('restore')
    except Exception as e:
        log('restore fallback failed: %s' % e)


def detect_node():
    out = kubectl('get', 'nodes', '-o', 'name').strip().splitlines()
    if len(out) != 1:
        raise SystemExit('multiple nodes found; specify --node')
    return out[0].split('/', 1)[1]


def self_test():
    jp = '{.metadata.annotations.' + CONFIG_KEY.replace('.', '\\.') + '}'
    assert jp == '{.metadata.annotations.alibabacloud\\.com/ppu-mig-config}'
    assert change_cards([2, 3], [], [], []) == [2, 3]
    assert change_cards([], [], [3, 2, 1, 0], [5]) == [0, 1, 2, 3, 5]
    assert change_cards([2, 3], [], [], [2]) == [2, 3]
    assert change_cards([], [4], [], []) == [4]
    assert planner.parse_demand('ppu=12,ppu-28u.4g48gb=8') == {
        'ppu': 12, 'ppu-28u.4g48gb': 8}
    plan, key = planner.solve({'ppu': 12, 'ppu-28u.4g48gb': 8}, CARDS)
    assert plan == (12, 4, 0) and key[0] == 0, (plan, key)
    add4, add8, del4, del8 = planner.plan_changes(plan, {0, 1}, set(), set(range(2, 16)))
    assert (add4, add8, del4, del8) == ([2, 3], [], [], []), (add4, add8, del4, del8)
    add4, add8, del4, del8 = planner.plan_changes(
        (16, 0, 0), {0, 1, 2, 3}, {5}, set(range(6, 16)) | {4})
    assert (add4, add8, del4, del8) == ([], [], [3, 2, 1, 0], [5]), (add4, add8, del4, del8)
    order = {'ppu': [2, 3], 'ppu-28u.4g48gb': [0, 0, 1, 1]}
    got = parse_alloc_cards(
        'n-ppu-28u.4g48gb-2,ppu-28u.4g48gb,0,0:;', order)
    assert got == {1}, got
    got = parse_alloc_cards(
        'n-ppu-1,ppu,0,0:;n-ppu-28u.4g48gb-3,ppu-28u.4g48gb,0,0:;', order)
    assert got == {3, 1}, got
    assert parse_alloc_cards('n-ppu-28u.4g48gb-9,ppu-28u.4g48gb,0,0:;', order) == set()
    assert parse_alloc_cards('junk-without-ppu', order) == set()
    assert parse_alloc_cards('', order) == set()
    # 配置来源优先级：annotation 直配 > label+ConfigMap 档位 > 无
    assert PROFILE_LABEL == 'alibabacloud.com/ppu-mig-config-profile'
    assert CONFIGMAP_NAME == 'ppu-mig-config'
    jp = '{.metadata.labels.' + PROFILE_LABEL.replace('.', '\\.') + '}'
    assert jp == '{.metadata.labels.alibabacloud\\.com/ppu-mig-config-profile}'
    print('self-test OK')


def main():
    ap = argparse.ArgumentParser(description='PPU MIG Manager (annotation-driven)')
    ap.add_argument('--node', help='node name (default: auto-detect single node)')
    ap.add_argument('--interval', type=int, default=30)
    ap.add_argument('--once', action='store_true', help='run reconcile once and exit')
    ap.add_argument('--dry-run', action='store_true', help='print changes only')
    ap.add_argument('--self-test', action='store_true')
    args = ap.parse_args()
    if args.self_test:
        self_test()
        return
    node = args.node or detect_node()
    log('managing node %s (interval=%ds)' % (node, args.interval))
    recover_interrupted(node)
    while True:
        try:
            r = reconcile(node, args.dry_run)
            log('reconcile: %s' % r)
        except Exception as e:
            log('reconcile crashed: %s' % e)
        if args.once:
            break
        time.sleep(args.interval)


if __name__ == '__main__':
    main()
