#!/bin/bash
# PPU 节点级组件一键安装（Pod 形态，v2.11.0-ppu.2）
# 用法：解包 ppu-node-components-v2.11.0-ppu.2.tgz 后，在 node/ 目录执行
#       bash install.sh
# 前置：containerd（ctr 可用）、kubectl 可用、PPU 驱动正常（ppu-smi -L）
# 幂等：可重复执行；已 import 的镜像自动跳过（ctr 幂等）。
set -e
cd "$(dirname "$0")"

VER=v2.11.0-ppu.2
IMG_TAR=images/hami-ppu-device-plugin-${VER}.tar
SCRIPT_DIR=/root/ppu-test

echo "== 1/4 导入 plugin 镜像 =="
ctr -n k8s.io images import "$IMG_TAR"

echo "== 2/4 宿主侧脚本（DS nsenter 跑这些路径，勿改）=="
install -d "$SCRIPT_DIR"
install -m 755 scripts/ppu-smi-exporter.py "$SCRIPT_DIR/"
install -m 755 scripts/ppu-mig-manager.py    "$SCRIPT_DIR/"
install -m 755 scripts/ppu-mig-planner.py    "$SCRIPT_DIR/"
install -m 755 scripts/ppu-mig-ctl.sh        "$SCRIPT_DIR/"
ln -sf "$SCRIPT_DIR/ppu-mig-ctl.sh" /usr/local/bin/ppu-mig-ctl.sh

echo "== 3/4 kubeconfig 检查 =="
if [ ! -f /etc/kubernetes/ppu-node.conf ]; then
  echo "!! 缺 /etc/kubernetes/ppu-node.conf（受限 SA kubeconfig）"
  echo "   组装方法见 pkg/device/ppu/NODE-ADD.md §C.0（RBAC + TokenRequest）。"
  echo "   若本节点已有 admin.conf 且为控制平面，可先 ln 应急，但生产必须用受限版。"
  exit 1
fi
echo "   /etc/kubernetes/ppu-node.conf OK"

echo "== 4/4 部署 DS（集群级，已存在则滚动更新）=="
kubectl apply -f manifests/ppu-device-plugin-ds.yaml
kubectl apply -f manifests/ppu-smi-exporter-ds.yaml

echo
echo "== 验收 =="
sleep 8
kubectl get ds -n kube-system | grep ppu- || true
kubectl logs -n kube-system -l app.kubernetes.io/component=hami-ppu-device-plugin --tail=3 2>/dev/null | grep serving || true
echo
echo "完成。后续升级：ctr import 新镜像 + kubectl rollout restart ds（秒级无损）。"
