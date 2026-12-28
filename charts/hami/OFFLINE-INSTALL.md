# HAMi 离线安装包（v2.11.0-ppu.2）

> 交付物：合并上游 `Project-HAMi:master` + PPU 后端改进（官方指标族
> 份额记账、exporter v2、三件套容器化 DS 化）的全量制品。含 PPU
> （阿里灵骏真武）后端，开箱支持 13+1 种异构硬件调度。

## 包内容

| 文件 | 说明 |
|---|---|
| `hami_v2.11.0-ppu.2.image.tgz` | HAMi 主镜像 `docker.io/projecthami/hami:v2.11.0-ppu.2`（scheduler extender / webhook / 各硬件 device plugin / monitor），amd64 |
| `hami-2.11.0.tgz` | 官方 helm chart 2.11.0（未修改，参数化安装） |
| `values-ppu.yaml` | PPU 集群推荐值（imageTag 指离线镜像、关 nvidia DS） |
| `ppu-node-components-v2.11.0-ppu.2.tgz` | **自研 PPU 节点级组件（Pod 形态）**：plugin 镜像 + DS manifests + 宿主侧脚本 + 一键 `install.sh`。**plugin/exporter 全部以 DS Pod 运行，不再使用 systemd 二进制安装** |
| `OFFLINE-INSTALL.md` | 本文件 |

**与官方镜像的差异**：不含 `libvgpu.so`（nvidia HAMi-Core，上限流/
显存限制功能），因构建环境离线无法编译 cuda 组件。scheduler / webhook /
monitor / 全部非 nvidia 硬件插件（含 PPU）不受影响；nvidia 卡场景
请用官方镜像。

## 内网镜像仓库交付（registry.pubdev.cloud）

v2.11.0-ppu.2 内网仓库交付目标为 `registry.pubdev.cloud/ai-platform`
（Harbor 私有，拉取需凭证）；有 registry 的环境推荐直接按仓库拉取/部署
（与离线包二选一，勿混用版本；`asllm-ppu` 大镜像首次推送耗时较长，
拉取前按 digest 校验）：

| 组件 | 仓库 tag | 部署方式 |
|---|---|---|
| HAMi 控制面 | `hami-ppu:v2.11.0-ppu.2` | Helm OCI：`oci://registry.pubdev.cloud/ai-platform/hami-ppu:2.11.0-ppu.2`（release `hami`，`kube-system`） |
| PPU plugin / exporter | `hami-ppu-device-plugin:v2.11.0-ppu.2` | DS `ppu-mig-device-plugin-ds` + `ppu-smi-exporter-ds`（复用同镜像） |
| MIG manager 运行时 | `hami-ppu-manager-runtime:v2.11.0-ppu.2` | DS `ppu-mig-manager`（`scripts/ppu-mig-ds-deploy.sh`） |
| Qwen4 推理镜像 | `asllm-ppu:2.2.1-post.qwen4.devel-pytorch2.13.0-ubuntu24.04-sail2.2.0-cuda13.0-sglang0.5.22-vllm0.27.0-py312` | `examples/ppu/qwen4-*.yaml` 业务 Pod |

> Harbor 为私有仓库，拉取需凭证；完整 tag、digest、Helm OCI 安装命令、
> 节点镜像映射与 DS 部署/验收步骤见
> [pkg/device/ppu/REGISTRY.md](../../pkg/device/ppu/REGISTRY.md)。
> 本离线包章节继续适用于无 registry 环境。

## 前置条件

1. Kubernetes ≥ 1.23，containerd 运行时；
2. 离线环境预存镜像（拉取策略 IfNotPresent，本地命中不访问网络）：
   - `registry.aliyuncs.com/google_containers/kube-scheduler:<集群版本>`
   - `registry.aliyuncs.com/google_containers/kube-webhook-certgen:v1.6.9`
3. PPU 节点驱动正常（`ppu-smi -L` 可列出全部卡）；需用 MIG 时
   宿主需存在驱动标准 SDK lib 目录 `/opt/pg1/targets/x86_64-linux/lib`
   （DS 挂入容器 `/opt/ppu-sdk/lib`，否则 MIG profile 输出 `Not Found`）。

## 集群侧安装（控制平面一次）

```bash
# 1) 导入主镜像（k8s.io namespace，kubelet 与 helm 均使用该存储）
ctr -n k8s.io images import hami_v2.11.0-ppu.2.image.tgz
ctr -n k8s.io images ls | grep projecthami/hami
#   期望：docker.io/projecthami/hami  v2.11.0-ppu.2

# 2) 安装（两种方式二选一）
helm install hami hami-2.11.0.tgz -n kube-system -f values-ppu.yaml
# 或：
helm install hami hami-2.11.0.tgz -n kube-system \
  --set imageTag=v2.11.0-ppu.2 \
  --set devicePlugin.enabled=false

# 3) 验收
kubectl get pods -n kube-system | grep hami
#   期望：hami-scheduler-<pod> 2/2 Running（kube-scheduler + vgpu-scheduler-extender）
#         hami-webhook-<pod>   1/1 Running
```

## 节点级组件安装（PPU 节点，Pod 形态）

> 三件套全部 DS 化：plugin（镜像内二进制）、exporter（nsenter 宿主
> python）、manager（nsenter 宿主 python）。宿主侧**只放脚本，不装
> 二进制、不注册 systemd**。升级 = `kubectl rollout restart ds`，
> 已跑 Pod 无损（kubelet checkpoint 保留设备注入）。

```bash
# 0) 解包（每台 PPU 节点）
mkdir -p /root/ppu-node && tar xzf ppu-node-components-v2.11.0-ppu.2.tgz -C /root/ppu-node
cd /root/ppu-node/node

# 1) 一键安装（推荐；分步见下）
bash install.sh

# ---- 分步展开（等价于 install.sh）----

# 1a) 导入 plugin 镜像
ctr -n k8s.io images import images/hami-ppu-device-plugin-v2.11.0-ppu.2.tar

# 1b) 宿主侧脚本（DS nsenter 跑这些路径，勿改）
install -d /root/ppu-test
install -m 755 scripts/ppu-smi-exporter.py /root/ppu-test/
install -m 755 scripts/ppu-mig-manager.py    /root/ppu-test/
install -m 755 scripts/ppu-mig-planner.py    /root/ppu-test/
install -m 755 scripts/ppu-mig-ctl.sh        /usr/local/bin/

# 1c) 受限 kubeconfig（C.0，worker 节点必做；control-plane 若已有可跳过）
#     RBAC + kubeconfig 组装见 pkg/device/ppu/NODE-ADD.md §C.0，
#     最终节点须有 /etc/kubernetes/ppu-node.conf

# 1d) 部署 DS（集群级，一次 apply 全节点覆盖）
kubectl apply -f manifests/ppu-device-plugin-ds.yaml
kubectl apply -f manifests/ppu-smi-exporter-ds.yaml
kubectl apply -f manifests/ppu-mig-manager-ds.yaml    # MIG 自动重切分（按需）

# 2) 可观测性 label（整卡显存记账，强烈建议随节点加入时打）
kubectl label node <node> aliyun.accelerator/ppu_mem=98304MiB --overwrite
```

**验收**：

```bash
kubectl get ds -n kube-system | grep ppu
#   期望：ppu-mig-device-plugin-ds / ppu-smi-exporter-ds
#         （+ ppu-mig-manager）全部 2/2（节点数即副本数）

kubectl logs -n kube-system -l app.kubernetes.io/component=hami-ppu-device-plugin --tail=3 | grep serving
#   期望：serving alibabacloud.com/ppu on .../alibabacloud.com-ppu.sock (N devices)

kubectl describe node <node> | grep -A4 Allocatable | grep ppu
#   期望：alibabacloud.com/ppu: N（+已切 MIG 规格）

curl -s 127.0.0.1:9402/metrics | grep -c '^# HELP'   # 期望 33
```

**PPU 调度冒烟**：

```bash
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: ppu-smoke
spec:
  restartPolicy: Never
  containers:
  - name: c
    image: <任意本地镜像>
    command: ["sleep", "30"]
    resources:
      limits:
        alibabacloud.com/ppu: "1"        # 整卡；MIG 用 ppu-28u.4g48gb 等
EOF
kubectl get pod ppu-smoke -o jsonpath='{.metadata.annotations.hami\.io/ppu-devices-allocated}'
#   期望：<node>-ppu-0,ppu,98304,100（份额非 0,0 即记账生效）
```

## 升级 / 回滚（节点级组件）

```bash
# 升级（秒级滚动，已跑 Pod 无损）
ctr -n k8s.io images import images/<新版本镜像>.tar   # 新节点镜像
kubectl rollout restart ds/ppu-mig-device-plugin-ds -n kube-system
kubectl rollout restart ds/ppu-smi-exporter-ds    -n kube-system
# 宿主脚本同步更新后还需重启 manager DS（nsenter 读宿主 /root/ppu-test）：
# kubectl rollout restart ds/ppu-mig-manager -n kube-system

# 回滚（镜像 tag 未变时重新拉起）
kubectl rollout undo ds/ppu-mig-device-plugin-ds -n kube-system
```

## 从旧版 systemd 形态迁移（v2.11.0-ppu.1 及以前）

```bash
# 1) 停并禁用 systemd（双跑会争 kubelet socket 与 annotation 写入）
systemctl stop ppu-mig-device-plugin ppu-smi-exporter
systemctl disable ppu-mig-device-plugin ppu-smi-exporter
systemctl stop ppu-mig-manager 2>/dev/null || true
systemctl disable ppu-mig-manager 2>/dev/null || true
# 2) 按上节安装 Pod 形态（镜像 import + 脚本 + DS apply）
# 3) 验收后可清理旧文件（可选）：
#    rm /etc/systemd/system/ppu-mig-device-plugin.service \
#       /etc/systemd/system/ppu-smi-exporter.service
#    systemctl daemon-reload
# 切换窗口约 1 分钟：期间新 Pod 不可调度到该节点，已跑 Pod 不受影响。
```

## 可观测性对接

- **分配视图**（官方指标族）：`kubectl -n kube-system port-forward
  svc/hami-scheduler 31993:31993` 后抓 `:31993/metrics`——
  `hami_vgpu_memory_allocated_bytes` / `hami_gpu_shared_count` /
  `hami_gpu_core_allocated_ratio` 等已含 PPU 份额；
- **使用视图**（设备级）：`ppu-smi-exporter`（:9402，33 族）；
- **Prometheus Operator（推荐，810E 2026-12-25 实测）**：集群安装
  kube-prometheus-stack（58.1.0 / operator v0.73.0，Grafana 可关闭）后，
  apply 仓库 `examples/ppu/ppu-monitoring-servicemonitor.yaml`：在
  `kube-system` 创建 `hami-scheduler-metrics` ServiceMonitor 以及
  `ppu-smi-exporter` Service + ServiceMonitor（无需手工修改 Prometheus
  配置；`serviceMonitorSelector` 为空 `{}` 时全集群匹配）。安装参数、离线
  镜像（kube-state-metrics 走 `m.daocloud.io` 镜像源、certgen）与 20/20
  Targets 实测见 `pkg/device/ppu/DEPLOY.md §A.9`。
- 未装 Prometheus Operator 时可退回静态抓取（仅演示）：

```yaml
scrape_configs:
- job_name: hami-scheduler
  kubernetes_sd_configs: [{role: endpoints}]
  relabel_configs:
  - source_labels: [__meta_kubernetes_service_name]
    regex: hami-scheduler
    action: keep
- job_name: ppu-node
  static_configs: [{targets: ['<node-ip>:9402']}]
```

## 已知边界

1. **nvidia vGPU 上限流不可用**（无 libvgpu.so）——纯 nvidia 整卡
   （`nvidia.com/gpu`）场景可用官方镜像或本镜像不做限制场景；
2. **PPU 整卡显存记账**依赖节点 label `aliyun.accelerator/ppu_mem`
   （如 `98304MiB`），缺失仅影响整卡 memory 指标不影响调度；
3. **使用视图 per-container 指标**（`hami_vgpu_*_used_*`）依赖
   HAMi-Core 运行时，PPU 裸直通 + MIG 硬隔离天然不适用，由设备级
   exporter 覆盖（独占模式容器↔设备 1:1）；
4. **无 registry 环境**：新节点接入前必须先 `ctr import` plugin
   镜像并放好脚本，否则 DS Pod `ImagePullBackOff`/`CrashLoop`
   （自愈：补齐后 kubelet 自动重试）；
5. **MIG 识别依赖 PPU SDK lib**：DS 默认 hostPath 挂载宿主
   `/opt/pg1/targets/x86_64-linux/lib` → 容器 `/opt/ppu-sdk/lib` 并设
   `LD_LIBRARY_PATH=/opt/ppu-sdk/lib`（810E 驱动标准路径）；驱动装在其
   他目录时需同步改 `ppu-device-plugin-ds.yaml`，否则容器内 `ppu-smi`
   对 MIG profile 输出 `Not Found`。
