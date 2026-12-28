# PPU（阿里灵骏真武）HAMi 部署指南

本文面向运维人员，提供**两种部署方式**，每种方式从空白机（仅安装了 PPU
驱动，无 K8s）开始，到业务 Pod 从 HAMi 调度 PPU 的完整教程。设计与
验收细节见同目录 [DESIGN.md](DESIGN.md)。内网镜像仓库 tag 与部署映射见
同目录 [REGISTRY.md](REGISTRY.md)。

## 如何选择部署方式

| 机型 | 推荐方式 | 原因 |
|---|---|---|
| **PPU-ZW810E** | **方式二（自研插件）** | 官方 `ack-ppu-device-plugin` v1.4.0 为 M890P 发布，在 810E 上 MIG 枚举失败（`error getting mig device name handle: Not Found`），仅整卡可用；自研插件完整支持 810E 整卡 + MIG |
| **M890P** | **方式一（官方插件）** | 官方插件原生支持 M890P 全部 14 种 MIG 规格 |
| 两种插件间转换 | 见方式三 | 官方 ↔ 自研 插件切换教程 |

已实测环境（方式二全程验证通过）：PPU-ZW810E（16 卡 × 98304MiB）、
Alibaba Cloud Linux 3（内核 5.10.134）、驱动 2.1.1-rbd225、
ppu-smi v1.22（初测）/ **v1.31**（HGGC 13.3，2026-12-17 复测：
`ppu-mig-ctl` drain/recreate-mig/verify/restore 全流程兼容）、
K8s v1.28.15、containerd 1.6.32。

> **公共依赖**：两种方式都只依赖驱动自带的 `ppu-smi` 与
> `/dev/alixpu_ppu<N>` 设备节点。以下组件**与 PPU 调度无关**、均不必
> 安装：ack-ppu-exporter（监控）、lingjun-cni（RDMA 机尾网络）、
> Netpila（灵骏托管版 ACK 默认已有）、ack-lingjun-aiast（PAI 故障自愈）。

---
---

# 方式一：官方 ack-ppu-device-plugin（M890P 适用）

## 1.1 前置检查（仅驱动，无 K8s 的空白机）

```bash
# ① 驱动与 ppu-smi 正常（应列出全部 PPU 卡）
ppu-smi -L
# 预期输出（MIG 已切的卡会多出缩进的 MIG 行）：
# PPU 0: PPU-M890P (UUID: GPU-...)
# ...共 N 卡

# ② 设备节点存在
ls /dev/alixpu_ppu0 /dev/alixpu /dev/alixpu_ctl

# ③ 机器可联网（安装 K8s 需拉取软件与镜像；离线环境按附录 B 准备）
```

## 1.2 搭建 K8s 集群（kubeadm + containerd + bridge CNI）

**① 系统准备**：

```bash
# 关闭 swap（kubelet 要求）
swapoff -a
sed -ri 's/.*swap.*/#&/' /etc/fstab

# 内核模块
cat <<'EOF' > /etc/modules-load.d/k8s.conf
overlay
br_netfilter
EOF
modprobe overlay && modprobe br_netfilter

# sysctl
cat <<'EOF' > /etc/sysctl.d/k8s.conf
net.bridge.bridge-nf-call-iptables  = 1
net.bridge.bridge-nf-call-ip6tables = 1
net.ipv4.ip_forward                 = 1
EOF
sysctl --system
```

**② 安装 containerd（≥1.6）**：

```bash
yum install -y containerd
mkdir -p /etc/containerd
containerd config default > /etc/containerd/config.toml
# systemd cgroup driver（K8s 1.28 必须）+ 国内 pause 镜像
sed -i 's/SystemdCgroup = false/SystemdCgroup = true/' /etc/containerd/config.toml
sed -i 's#sandbox_image = .*#sandbox_image = "registry.aliyuncs.com/google_containers/pause:3.9"#' /etc/containerd/config.toml
systemctl enable --now containerd
```

**③ 安装 kubeadm/kubelet/kubectl（v1.28，阿里云镜像源）**：

```bash
cat <<'EOF' > /etc/yum.repos.d/kubernetes.repo
[kubernetes]
name=Kubernetes
baseurl=https://mirrors.aliyun.com/kubernetes-new/core/stable/v1.28/rpm/
enabled=1
gpgcheck=1
gpgkey=https://mirrors.aliyun.com/kubernetes-new/core/stable/v1.28/rpm/repodata/repomd.xml.key
EOF
yum install -y kubelet kubeadm kubectl
systemctl enable kubelet
```

**④ 初始化单节点集群**：

```bash
kubeadm init \
  --image-repository registry.aliyuncs.com/google_containers \
  --kubernetes-version v1.28.15 \
  --pod-network-cidr=10.244.0.0/16 \
  --service-cidr=10.96.0.0/12

export KUBECONFIG=/etc/kubernetes/admin.conf   # 写入 /root/.bashrc 持久化
# 单节点：允许业务 Pod 调度到 control-plane 节点
kubectl taint nodes --all node-role.kubernetes.io/control-plane-
```

**⑤ 安装 bridge CNI**（验证机同款，零外部依赖；多节点组网可换
Flannel/Calico，与本部署无关）：

```bash
mkdir -p /etc/cni/net.d
cat <<'EOF' > /etc/cni/net.d/10-bridge.conflist
{
  "cniVersion": "1.0.0",
  "name": "bridge",
  "plugins": [
    {
      "type": "bridge", "bridge": "cni0", "isGateway": true, "ipMasq": true,
      "ipam": {
        "type": "host-local",
        "ranges": [[{"subnet": "10.244.0.0/24"}]],
        "routes": [{"dst": "0.0.0.0/0"}]
      }
    },
    {"type": "portmap", "capabilities": {"portMappings": true}}
  ]
}
EOF
```

**⑥ 验证集群**：

```bash
kubectl get nodes        # STATUS = Ready
kubectl run test --image=registry.aliyuncs.com/google_containers/pause:3.9
kubectl delete pod test
```

## 1.3 安装 HAMi

**① 安装 helm**（已装跳过）：

```bash
curl -fsSL https://mirrors.huaweicloud.com/helm/v3.16.3/helm-v3.16.3-linux-amd64.tar.gz | tar zx
mv linux-amd64/helm /usr/local/bin/
```

**② 编写 `ppu-values.yaml`**：

```yaml
devicePlugin:
  enabled: false            # PPU 场景不用 HAMi 内置 NVIDIA device plugin

scheduler:
  nodeLockExpire: 30s       # 节点锁过期时间。默认 5m 表示同节点 PPU Pod
                            # 背靠背串行间隔 5 分钟；生产按吞吐显式调小
                            #（30s 实测背靠背间隔 33s，见 DESIGN.md §7.4）
  # kube-scheduler 镜像与集群版本保持一致（国内源）
  kubeScheduler:
    image:
      registry: registry.aliyuncs.com
      repository: google_containers/kube-scheduler
      tag: v1.28.15
```

> PPU 设备注册项 `devices.ppu`（chart 默认 `enabled: true`）无需改动：
> `customresources` 已预置官方 M890P 全部 14 种 MIG 规格
> （`ppu-1u.2g24gb` ~ `ppu-64u.4g48gb`）。自定义切分规格时才需追加。

**③ 安装**（在 HAMi 源码根目录）：

```bash
helm upgrade --install hami ./charts/hami -n kube-system \
  --create-namespace -f ppu-values.yaml
```

**④ 确认**：

```bash
kubectl -n kube-system get pods | grep hami     # scheduler/webhook Running
# PPU 资源已注册进 kube-scheduler extender
kubectl -n kube-system get cm | grep scheduler   # scheduler ConfigMap 存在
```

## 1.4 安装官方 ack-ppu-device-plugin

**① 部署 DS**（`ack-ppu-device-plugin-ds.yaml`）：

```yaml
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: ack-ppu-device-plugin
  namespace: kube-system
  labels:
    app: ack-ppu-device-plugin
spec:
  selector:
    matchLabels:
      app: ack-ppu-device-plugin
  template:
    metadata:
      labels:
        app: ack-ppu-device-plugin
    spec:
      priorityClassName: system-node-critical
      tolerations:
      - operator: Exists
      containers:
      - name: ppu-device-plugin
        image: registry-cn-wulanchabu.ack.aliyuncs.com/acs/ppu-device-plugin:v1.4.0-8a13b6d4-topology-aliyun
        command: ["/opt/run.sh"]
        args: ["--enable-topology"]
        imagePullPolicy: IfNotPresent
        securityContext:
          privileged: true
        volumeMounts:
        - {mountPath: /var/lib/kubelet/device-plugins, name: device-plugin}
        - {mountPath: /dev, name: dev}
        - {mountPath: /sys, name: sys, readOnly: true}
      volumes:
      - {name: device-plugin, hostPath: {path: /var/lib/kubelet/device-plugins}}
      - {name: dev, hostPath: {path: /dev}}
      - {name: sys, hostPath: {path: /sys}}
```

```bash
kubectl apply -f ack-ppu-device-plugin-ds.yaml
```

> 镜像仓库 `registry-cn-wulanchabu.ack.aliyuncs.com` 为阿里云 ACK
> 专用仓库。非 ACK 环境拉取失败时，从任一可达的 ACK 集群
> `docker/pull&save` 导出后导入本地（附录 B）。

**② 验证资源上报**（≤60s）：

```bash
kubectl -n kube-system get ds ack-ppu-device-plugin   # DESIRED=READY
kubectl get node -o jsonpath='{.items[0].status.allocatable}'
# 预期含：
#   "alibabacloud.com/ppu":"16"                # 整卡
#   "alibabacloud.com/ppu-<spec>":"<count>"    # 已切的 MIG 规格（若有）
```

## 1.5 从 HAMi 调用（业务 Pod）

**整卡 Pod**：

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: ppu-whole-demo
spec:
  restartPolicy: Never
  containers:
  - name: main
    image: <业务镜像>
    resources:
      limits:
        alibabacloud.com/ppu: 1     # 1 = 单卡；2 = 独占两卡，以此类推
```

**MIG Pod**（要求节点已按附录 A 切分 MIG）：

```yaml
    resources:
      limits:
        alibabacloud.com/ppu-4g48gb: 1    # 规格 = MIG 切分的 CI 档位名
```

```bash
kubectl get pod ppu-whole-demo -w    # 约 10~35s Running
# HAMi 调度证据：hami-scheduler 日志 "Successfully bound"
kubectl -n kube-system logs deploy/hami-scheduler --tail=20 | grep bound
```

## 1.6 调用注意事项

1. **单容器单 MIG 规格**：一个容器只能请求一种 `ppu-<spec>` 资源；
   Pod 内多个容器必须请求**同一规格**，否则被 hami-webhook 拒绝。
2. **`ppu` 与 `ppu-<spec>` 不混用**：同一容器同时请求整卡与 MIG
   资源会被拒绝（HAMi PPU 语义约束）。
3. **规格必须先切分再请求**：规格未切分或不在
   `devices.ppu.customresources` 清单内 → Pod 一直 Pending
   （`insufficient alibabacloud.com/ppu-<spec>`），HAMi 识别失败
   会优雅降级不抢占其他资源。
4. **同节点串行**：同一节点的 PPU Pod 背靠背调度间隔 ≈
   `scheduler.nodeLockExpire`（节点锁）。吞吐敏感务必调小该值。
5. **不请求 PPU 资源的 Pod 完全不受影响**（不经过 HAMi）。
6. **跨节点**：Pod 未指定 nodeSelector 时由 HAMi 在全部就绪 PPU
   节点间选择；多节点部署时每台 PPU 节点重复 §1.2/§1.4。

## 1.7 部署验收清单

- [ ] `ppu-smi -L` 列出全部卡
- [ ] `kubectl get nodes` 全部 Ready
- [ ] hami-scheduler / hami-webhook Running
- [ ] ack-ppu-device-plugin DS 就绪
- [ ] 节点 Allocatable 出现 `alibabacloud.com/ppu`
- [ ] 整卡 Pod Running + `Successfully bound`
- [ ] MIG Pod Running（如已切分）

---
---

# 方式二：自研 hami-ppu-device-plugin（旧称 ppu-mig-device-plugin；PPU-ZW810E 适用，推荐）

> 与方式一的差异只有 §2.4（设备上报层）：自研插件
> `hami-ppu-device-plugin`（v2.11.0-ppu.2 起为 DaemonSet 部署，见
> `NODE-ADD.md §C.14`；下方 systemd 步骤为旧版兼容参考）同时接管
> **整卡 + MIG** 上报（官方插件在 810E 上 MIG 枚举失败且整卡清单不剔除
> MIG 卡，存在混布冲突）。
> 其余步骤（K8s/HAMi/调用）与方式一相同，为自包含完整重复。

## 2.1 前置检查（仅驱动，无 K8s 的空白机）

```bash
ppu-smi -L                                        # 列出全部 810E 卡
ls /dev/alixpu_ppu0 /dev/alixpu /dev/alixpu_ctl   # 设备节点在位
# 如需 MIG，按附录 A 切分（可在装完 K8s 后再做）
```

## 2.2 搭建 K8s 集群（kubeadm + containerd + bridge CNI）

与 **§1.2 完全相同**，逐步执行 §1.2 ① ~ ⑥（系统准备 → containerd →
kubeadm/kubelet/kubectl → init → bridge CNI → 验证）。

## 2.3 安装 HAMi

与 **§1.3 完全相同**（helm 安装 → `ppu-values.yaml` →
`helm upgrade --install` → 确认）。

> `devices.ppu.customresources` 默认清单**已含 810E 实测规格**
> `ppu-28u.4g48gb` 与 `ppu-64u.8g96gb`（4g48gb/8g96gb GPU instance
> 的默认 compute instance 切分），810E 无需修改。

## 2.4 部署自研插件（Pod/DS 模式，与方式一的唯一差异）

> **v2.11.0-ppu.2 最终组件镜像（2026-12-25）**：
> 内网仓库 `registry.pubdev.cloud/ai-platform/hami-ppu-device-plugin:v2.11.0-ppu.2`
> （与下方本地名同 digest；完整 tag/digest/部署映射见
> [REGISTRY.md](REGISTRY.md)），本地兼容名
> `docker.io/library/hami-ppu-device-plugin:v2.11.0-ppu.2`
> （sha256 `728ced80543049379bd54823f17d8f44d0a315d8b03956b2d23201b185394a7b`，
> hami 镜像 ubuntu 层 + buildkit Dockerfile 正规构建 + 改名二进制 +
> ppu-smi sdk；已双节点 DS 上线）。本地导出 tar：
> `dist/hami-ppu-device-plugin-v2.11.0-ppu.2.tar`（334,817,792 字节，
> sha256 `dfc623dd9503c5b49af5848f8d14d8ea10ebfe0e2ae6ec68ae3eaa5705a186b4`）；
> 离线包内 `images/hami-ppu-device-plugin-v2.11.0-ppu.2.tar`。DS 接入、
> hostPath SDK lib（MIG 必需）与线上 MIG 实测见 `NODE-ADD.md §C.14`。

> **离线制品**：节点级三件套以 `ppu-node-components-v2.11.0-ppu.2.tgz`
> 交付（镜像 tar + DS manifests + 宿主脚本 + `install.sh`）。旧
> `dist/ppu-mig-v3.9.6-linux-amd64.tar.gz`（systemd 二进制 +
> `hami-scheduler-image-v3.9.6.tar`）仅存量迁移参考，新节点不再使用；
> hami-scheduler 使用正式镜像 `hami:v2.11.0-ppu.2`（§2.3）。

**① 准备镜像**（两节点均已导入；新节点见 NODE-ADD §C.3）：

```bash
ctr -n k8s.io images import dist/hami-ppu-device-plugin-v2.11.0-ppu.2.tar
ctr -n k8s.io images ls | grep 'hami-ppu-device-plugin:v2.11.0-ppu.2'
# 源码开发自测（可选）：go test ./cmd/hami-ppu-device-plugin/ 9 项通过
```

**② 部署 DaemonSet**（-plugin/cgroup 放行/annotator 一体；镜像内已带
改名二进制 + ppu-smi sdk）：

```bash
# 前置（每节点）：/etc/kubernetes/ppu-node.conf（NODE-ADD §C.0）+
# 宿主 SDK lib 路径 /opt/pg1/targets/x86_64-linux/lib 在位
kubectl apply -f examples/ppu/ppu-device-plugin-ds.yaml
kubectl -n kube-system rollout status ds/ppu-mig-device-plugin-ds --timeout=120s
kubectl -n kube-system get pods -l app.kubernetes.io/component=hami-ppu-device-plugin -o wide
```

> 三件套另两件：exporter 见 §A.5（`ppu-smi-exporter-ds`），MIG manager
> 见 §A.4（`ppu-mig-manager`）。旧版 systemd 二进制/unit 自
> v2.11.0-ppu.2 起废弃，仅存量节点迁移参考（迁移 SOP 见
> `charts/hami/OFFLINE-INSTALL.md`；先 disable 旧 unit 防双跑）。

**关键参数**（DS 的 args 已按此设置，改参数请改 DS yaml 后 apply）：

| 参数 | 默认 | 说明 |
|---|---|---|
| `--report-whole-cards` | off | **接管模式**：整卡 + MIG 全量上报，MIG 已切卡自动从整卡清单剔除。810E 必开，替代官方插件 |
| `--enumerate-interval` | 30s | 枚举周期（DS 传 10s，MIG 变更快反映到节点资源） |
| `--kubeconfig` | in-cluster | **annotator** 的 kubeconfig 路径；DS 经 hostPath 挂 `/etc/kubernetes/ppu-node.conf` |
| `--node-name` | hostname -s | annotator 写注解的目标节点名；DS 通过 fieldRef `NODE_NAME` 传入 |
| `--topo-annotate-interval` | 5m | annotator 布局+拓扑注解刷新周期（fingerprint 未变跳过 patch） |
| `--ppu-smi` | /usr/bin/ppu-smi | ppu-smi 路径（镜像内 `/usr/local/bin/ppu-smi`，DS 显式指定） |
| `--resource-prefix` | alibabacloud.com/ | 资源名前缀，须与 HAMi values 一致 |
| `--device-plugin-dir` | /var/lib/kubelet/device-plugins | kubelet 插件注册目录 |

**注解**（annotator 写入节点，`kubectl get node -o json` 可见）：

```
alibabacloud.com/ppu-mig-layout:
  {"version":1,"node":"<name>","updatedAt":"...",
   "devices":[{"id":"ppu0-gi0-ci0","card":0,"numa":4,"spec":"ppu-28u.4g48gb"},...],
   "topology":{"pairs":[{"a":"ppu0","b":"ppu1","score":10},...]}}
```

HAMi scheduler 的 PPU 后端解析该注解获得每实例的卡归属（`ppuCard`）
与 NUMA 拓扑，实现卡亲和调度（binpack/spread/topology-aware 分派）
与 ScoreNode 碎片感知。**注解缺失时 Fit 安全退化为倒序 FirstFit**
（v2.1 行为），不影响调度可用性。

> 中台平台侧校验：PPU MIG 规格要求所有候选节点的布局注解完整且与
> allocatable 对齐；选择 `topology-aware` 时还要求 `topology.pairs`
> 覆盖节点布局中的全部物理卡对且分数为整数。平台仅对 PPU MIG 暴露
> 卡级 `topology-aware`（整卡策略不暴露），节点级策略仅
> `binpack`/`spread`；`mutex` 未作为平台选项暴露，PPU 实例按独占
> 调度（HAMi `Fit` 拒绝已占用设备）。

**③ 确认官方插件不存在**（接管模式不与官方插件并存，会双重上报）：

```bash
kubectl -n kube-system get ds ack-ppu-device-plugin 2>/dev/null && \
  kubectl -n kube-system delete ds ack-ppu-device-plugin
```

**④ 验证资源上报**（≤40s = 1 枚举周期 + kubelet 同步）：

```bash
kubectl -n kube-system rollout status ds/ppu-mig-device-plugin-ds --timeout=120s
kubectl -n kube-system logs -l app.kubernetes.io/component=hami-ppu-device-plugin --tail=20
# 预期日志（示例：卡 0 已切 MIG，其余 15 卡整卡）：
# serving alibabacloud.com/ppu on .../alibabacloud.com-ppu.sock (15 devices)
# serving alibabacloud.com/ppu-28u.4g48gb on ... (2 devices)

kubectl get node -o jsonpath='{.items[0].status.allocatable}'
# 预期含："alibabacloud.com/ppu":"15" 与 "alibabacloud.com/ppu-28u.4g48gb":"2"
```

**⑤ 调度增强验收（卡亲和，v3.7+）**：插件启动后 ~1 个 annotator
周期（默认 5min；`rollout restart ds/ppu-mig-device-plugin-ds` 立即
触发）应写出布局注解：

```bash
kubectl get node <node> -o jsonpath='{.metadata.annotations.alibabacloud\.com/ppu-mig-layout}' \
  | python3 -m json.tool | head -20
# 预期：devices 含全部 MIG 实例（id/card/numa/spec/gi），
#       topology.pairs 为全卡对 (a,b,score) 列表

# 业务 Pod 调度后，确认 hami-scheduler 卡亲和分支：
kubectl -n kube-system logs deploy/hami-scheduler -c vgpu-scheduler-extender \
  --since=5m | grep "Fit dispatch"
# 预期示例（集群默认 spread，多实例跨卡）：
#   "Fit dispatch" branch="spread" candidates=4 hasCardInfo=true
#     gpuPolicy="spread" nums=2 cards=["<node>-...-3@1",...,"-0@0"]
```

policy 由 pod 注解 `hami.io/gpu-scheduler-policy` 或集群默认
（`--gpu-scheduler-policy`）决定：`topology-aware`（多实例组合
取互连分数最优，同卡 +300 加权）/ `spread`（每实例一卡，空闲卡
不足时该容器调度失败）/ 默认 binpack（尽量同卡聚集，卡间
tie 高卡号胜出）。注解缺失或布局漂移时 Fit 安全退化为倒序
FirstFit（v2.1 行为），不影响可用性。

## 2.5 从 HAMi 调用（业务 Pod）

**整卡 Pod**：

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: ppu-whole-demo
spec:
  restartPolicy: Never
  containers:
  - name: main
    image: <业务镜像>
    resources:
      limits:
        alibabacloud.com/ppu: 1
```

**MIG Pod**：

```yaml
    resources:
      limits:
        alibabacloud.com/ppu-28u.4g48gb: 1
```

```bash
kubectl get pod ppu-whole-demo -w
kubectl -n kube-system logs deploy/hami-scheduler --tail=20 | grep bound
# MIG Pod 绑定注解格式：
# "hami.io/ppu-devices-allocated": "<node>-ppu-28u.4g48gb-1,ppu-28u.4g48gb,0,0"
```

**MIG Pod 容器内注入**（自研插件 Allocate 返回）：

| 项 | 值 |
|---|---|
| env `CUDA_VISIBLE_DEVICES` | `MIG-<uuid>`（NVIDIA MIG 惯例，`ppu-smi -L` 的实例 UUID，与 NVIDIA 格式完全一致） |
| env `PPU_MIG_VISIBLE_DEVICES` | `<ppu>:<gi>:<ci>`（自研约定） |
| 挂载 | `/dev/alixpu_ppu<N>` + `/dev/alixpu` + `/dev/alixpu_ctl` |

## 2.6 调用注意事项

方式一 §1.6 的 1~6 条**全部适用**，另加：

7. **多实例请求支持**（实测）：
   - `alibabacloud.com/ppu: N` → N 张整卡进同一容器；
   - `alibabacloud.com/ppu-<spec>: N` → N 个同规格 MIG 实例进同一
     容器；env 聚合为逗号列表
     （`CUDA_VISIBLE_DEVICES=MIG-<uuid1>,MIG-<uuid2>`、
     `PPU_MIG_VISIBLE_DEVICES=0:0:0,0:4:0`），共享设备节点
     （`/dev/alixpu`、`/dev/alixpu_ctl`）只挂载一次；
   - 资源耗尽时 HAMi 正确拒绝（记账精确到实例，无超卖）。
8. **MIG Pod 的设备挂载完全依赖自研插件**：HAMi 的 MIG 路径不
   patch pod volumeMounts（与整卡路径不同），插件进程停止期间新建
   MIG Pod 无法获得设备节点（已运行的 Pod 不受影响）。
8. **MIG 结构变更自动感知**：改切分（附录 A）后等待 1 个枚举周期
   （10s），节点资源自动增减，无需重启插件。
9. **ListAndWatch 自愈日志属正常**：kubelet 偶发断流时插件自动
   re-register（日志 `ListAndWatch ... exited; re-registering`，
   v2.1 watchdog），数秒内资源恢复，无需人工干预。
10. **锁与驱逐安全**（实测）：Pod 被 aiast 强制驱逐/`kubectl delete
    --force` 后，HAMi 锁与记账即时清理，后继 Pod 约 5s 正常调度，
    无死锁。

## 2.7 部署验收清单

- [ ] §1.7 全部项
- [ ] `kubectl -n kube-system get ds ppu-mig-device-plugin-ds` READY 2/2（按集群节点数），plugin Pod Running 且 serving 日志正常
- [ ] （可选）exporter `ppu-smi-exporter-ds` Running + manager `ppu-mig-manager` DS READY（§A.4/§A.5）
- [ ] `go test ./cmd/hami-ppu-device-plugin/` 9 项通过（源码开发/升级时）
- [ ] 整卡 + MIG Pod 并存 Running（混布无冲突）

---
---

# 方式三：官方 ↔ 自研 插件相互转换

HAMi 层（§1.3 安装的 chart）**不感知**设备由哪个插件上报——转换只
需换设备上报层，HAMi values 不动。

**转换通用注意事项**：

- 切换窗口（约 1~2 分钟）内**新建** Pod 会 Pending（资源暂时消失），
  建议低峰操作；
- **运行中**的 Pod 不受影响（kubelet 不回收已分配设备）；
- 转换后必须验证节点资源（§3.1 ④ / §3.2 ③）再放业务。

## 3.1 官方插件 → 自研插件（如 M890P 机器退役、810E 新机上线）

```bash
# ① 卸载官方插件
kubectl -n kube-system delete ds ack-ppu-device-plugin

# ② 按 §2.4 ① ② 导入镜像并 apply 自研插件 DS（Pod 模式，接管模式）
kubectl apply -f examples/ppu/ppu-device-plugin-ds.yaml
kubectl -n kube-system rollout status ds/ppu-mig-device-plugin-ds --timeout=120s

# ③ 确认官方插件 socket 已清理（kubelet 停止旧 endpoint 后自动释放；
#    若有残留可手动清理）
ls /var/lib/kubelet/device-plugins/    # 只应剩 kubelet.sock 与自研两个 sock

# ④ 验证资源
kubectl get node -o jsonpath='{.items[0].status.allocatable}'
# 预期："alibabacloud.com/ppu":"15" + "alibabacloud.com/ppu-28u.4g48gb":"2"
#（数字随本机 MIG 状态变化）
```

## 3.2 自研插件 → 官方插件

> **810E 上转回官方插件后 MIG 资源消失**（官方枚举失败），整卡上报
> 为全卡数且**不剔除已切 MIG 的卡**（混布冲突风险），仅排障时临时使用。

```bash
# ① 停用自研插件 DS（旧版 systemd 节点执行 systemctl disable --now ppu-mig-device-plugin）
kubectl -n kube-system delete ds ppu-mig-device-plugin-ds --ignore-not-found
#    各节点等 Pod 退出后清理旧 socket：
rm -f /var/lib/kubelet/device-plugins/alibabacloud.com-ppu*.sock

# ② 部署官方插件（yaml 见 §1.4 ①）
kubectl apply -f ack-ppu-device-plugin-ds.yaml

# ③ 验证资源
kubectl -n kube-system get ds ack-ppu-device-plugin   # READY
kubectl get node -o jsonpath='{.items[0].status.allocatable}'
# 预期（810E）："alibabacloud.com/ppu":"16"，无任何 ppu-<spec>
# 预期（M890P）：整卡 + 已切 MIG 规格资源
```

## 3.3 卸载（完全清理）

```bash
# 卸载 HAMi
helm -n kube-system uninstall hami
# 卸载自研插件（方式二，Pod/DS 模式）
kubectl -n kube-system delete ds ppu-mig-device-plugin-ds ppu-smi-exporter-ds ppu-mig-manager --ignore-not-found
kubectl -n kube-system delete sa ppu-node-annotator --ignore-not-found
#    各节点清理宿主脚本/旧 unit/socket（旧 systemd 节点额外
#    systemctl disable --now ppu-mig-device-plugin ppu-smi-exporter ppu-mig-manager）
rm -f /root/ppu-test/ppu-smi-exporter.py /root/ppu-test/ppu-mig-manager.py \
      /root/ppu-test/ppu-mig-planner.py /root/ppu-test/ppu-mig-ctl.sh
rm -f /var/lib/kubelet/device-plugins/alibabacloud.com-ppu*.sock
# 卸载官方插件（方式一）
kubectl -n kube-system delete ds ack-ppu-device-plugin
```

---
---

# 附录 A：MIG 切分运维（两种方式通用，810E 实测档位）

> **推荐工具**：`scripts/ppu-mig-ctl.sh` 把本附录流程封装为
> `drain → enable/disable → verify → restore` 四条命令（fd 硬检查、
> 注解收敛等待、防忘记 uncordon）。示例：
>
> ```bash
> ./ppu-mig-ctl.sh drain 0            # 停 exporter、卸官方插件、cordon、等 fd 释放
> ./ppu-mig-ctl.sh enable 0 4g48gb,4g48gb   # ppu-smi -mig 1 + mig -cgi ... -C
> ./ppu-mig-ctl.sh verify             # ppu-smi/节点注解/allocatable 三方核对
> ./ppu-mig-ctl.sh restore            # uncordon + 恢复 exporter
> ```
>
> 无脚本环境按下面手动步骤执行。

**切分/取消切分前必须释放设备占用**（驱动要求独占），标准流程：

```bash
# ① 停监控 exporter（持有 /dev/alixpu_ppu* 的 fd）
systemctl stop gpu_exporter

# ② 方式一：官方插件持有设备 fd，须先卸载
kubectl -n kube-system delete ds ack-ppu-device-plugin
# 方式二：自研插件不持有设备 fd（仅调 ppu-smi 子进程），可不停；
# MIG 结构变化会在下个枚举周期自动反映

# ③ 轮询等待设备 fd 释放（实测约 35s）
while fuser /dev/alixpu_ppu0 2>/dev/null; do sleep 5; done

# ④ MIG 操作（示例：卡 0 开 MIG 并切 2 个 4g48gb GPU instance）
ppu-smi -mig 1 -i 0
ppu-smi mig -cgi 4g48gb,4g48gb -C    # 各自带 1 个默认 28u.4g48gb CI

# 常用查询
ppu-smi -L            # 卡清单 + MIG 实例（MIG-uuid）
ppu-smi mig -lgi      # GPU instances
ppu-smi mig -lci      # compute instances（GI/CI 编号）

# ⑤ 恢复
systemctl start gpu_exporter
# 方式一需重装官方插件：kubectl apply -f ack-ppu-device-plugin-ds.yaml
# 方式二等待 1 个枚举周期（10s）自动反映，无需操作
```

**810E 实测 MIG 档位**：

| GPU instance（`-cgi`） | 每卡上限 | 默认 compute instance（CI） | 资源名 |
|---|---|---|---|
| `4g48gb` | 2 | `28u.4g48gb` | `alibabacloud.com/ppu-28u.4g48gb` |
| `8g96gb` | 1 | `64u.8g96gb` | `alibabacloud.com/ppu-64u.8g96gb` |

MIG Pod 请求的规格 = **CI 档位名**（`ppu-<ci-spec>`）。

## A.1 布局规划：`ppu-mig-planner.py`（B 层，切多少张卡数据驱动）

> `scripts/ppu-mig-planner.py`：给定负载画像（需求向量），枚举全卡
> 切分组合，输出最优布局与 `ppu-mig-ctl` 执行序列。把"每张卡切
> 什么"从运维经验变成可复核的计算。

```bash
# 需求向量（HAMi 记账口径，一 Pod 请求单规格）
python3 ppu-mig-planner.py --demand "ppu=10,ppu-28u.4g48gb=6"   # 10 整卡 Pod + 6 个 28u 实例并发
python3 ppu-mig-planner.py --demand-file demand.txt              # 文件读（# 注释行忽略）
python3 ppu-mig-planner.py --demand "ppu=12,ppu-28u.4g48gb=8" --current <node名>   # 读节点布局注解，输出最小变更集
python3 ppu-mig-planner.py --demo                                # 内置场景演示
python3 ppu-mig-planner.py --self-test                           # 内置断言自检
```

`--current` 模式读节点 `alibabacloud.com/ppu-mig-layout` 注解解析现状
（整卡/2x4g48gb/8g96gb 分组），与目标布局求**最小变更集**：复用已有
同档位 MIG 卡、新增从整卡池选（低卡号）、缩减回收高卡号、跨档位转换
时回收卡并入候选池。810E 实测：现状 14 整卡+2×2x4g48gb 时
`--demand "ppu=12,ppu-28u.4g48gb=8" --current <node>` 输出
"保持不动 4g48gb [0,1] + 新切卡 [2,3]"的命令序列。

规划目标（按序，均有 `--self-test` 断言覆盖）：

1. **最小化缺口**：需求不可满足时缺口最少（如 40×28u 上限 32 →
   明确提示缺 8，而非静默半切）；
2. **最小化浪费**：满足需求时空闲实例最少；
3. **保留整卡**（保留大节点语义）：空闲产能优先保持整卡形态——
   纯整卡需求时输出全恢复整卡；
4. **聚集切分**：MIG 卡数最少（12×28u → 6 卡满切，不是 12 卡半切）。

**局限**：静态规划只保证容量供给与聚集形态；哪个 Pod 落哪张卡由
HAMi Fit 在调度时决定（`Fit picked` 日志，§C.7）。

## A.2 自动重切分：`ppu-mig-manager.py`（annotation 驱动，810E 版 MIG Manager）

> `scripts/ppu-mig-manager.py`：对齐 NVIDIA GPU Operator MIG Manager
> 形态——运维/上层只改一个 annotation，manager 自动 reconcile
> （planner 算最小变更集 → ppu-mig-ctl 执行 drain/disable/enable/
> verify/restore 全链）。810E 实机验证扩容/缩减/幂等/硬中断自愈。

**annotations**（`kubectl annotate --overwrite`，注意值含 `=,/` 须用
annotation 而非 label）：

| key | 语义 |
|---|---|
| `alibabacloud.com/ppu-mig-config` | 目标布局（planner demand 语法，如 `ppu=12,ppu-28u.4g48gb=8`） |
| `alibabacloud.com/ppu-mig-state` | `disabled` / `applying` / `success[:shortage=N]` / `error:<msg>` |
| `alibabacloud.com/ppu-mig-applied-config` | 已成功应用的目标值（重启动后防重复执行） |

**部署**（Pod/DS 模式，主路径）：

见 §A.4（`kube-system/ppu-mig-manager` DaemonSet，nsenter 宿主脚本 +
受限 SA kubeconfig）；新节点脚本落盘见 `NODE-ADD.md §C.3`。旧版
systemd 常驻（`ppu-mig-manager.service`）自 v2.11.0-ppu.2 起废弃，
仅存量节点迁移参考——启用 DS 前先
`systemctl disable --now ppu-mig-manager` 防双跑。

```bash
python3 ppu-mig-manager.py --self-test   # 部署/升级前自检
kubectl -n kube-system rollout status ds/ppu-mig-manager --timeout=120s
# 旧版 systemd 节点日志：journalctl -u ppu-mig-manager -f
```

**使用**（唯一人工动作 = 改 config annotation）：

```bash
# 扩容：12 整卡 + 4 张 2x4g48gb（8×28u）
kubectl annotate node <node> alibabacloud.com/ppu-mig-config="ppu=12,ppu-28u.4g48gb=8" --overwrite
# 缩回基线：14 整卡 + 2 张 2x4g48gb
kubectl annotate node <node> alibabacloud.com/ppu-mig-config="ppu=14,ppu-28u.4g48gb=4" --overwrite
# 停用管理（保留现状）
kubectl annotate node <node> alibabacloud.com/ppu-mig-config="disabled" --overwrite
```

30s 内 manager 检测到 config 变化并执行；日志有完整执行链
（DS：`kubectl -n kube-system logs ds/ppu-mig-manager -f`；旧版
systemd 节点：`journalctl -u ppu-mig-manager -f`）。执行期间整节点
cordon（drain 语义），verify 三方核对通过后自动 restore（uncordon +
exporter 重启），`state=success` 收尾。

**状态机与安全约束**：

1. `applying` 中不重入（单线程同步执行）；manager 崩溃/被 stop →
   DS / 旧版 systemd 自动拉起 → **启动自愈**：清 stale applying、
   检测 cordon/exporter 残留自动跑 `ppu-mig-ctl restore`（幂等），
   reconcile 按现状重算变更集继续——中断不落坏态；
2. `error` 后跳过重试，人工确认后删除 state annotation 触发：
   `kubectl annotate node <node> alibabacloud.com/ppu-mig-state-`；
3. 需求有缺口（如 40×28u 上限 32）→ 执行最优可达布局，
   `state=success:shortage=8` 显式标注；
4. 变更集最小化：扩容复用已有 MIG 卡（低卡号）、缩减回收高卡号、
   跨档位转换复用回收卡——同现状满足的卡不动（810E 实测：扩容只
   `add4=[2,3]`，缩减只 `del4=[3,2]`，ppu0/ppu1 全程不动）；
5. **占用驱逐**（810E 实测，2026-12-14）：变更集命中的卡若被 Pod
   占用，执行顺序为 cordon（挡新 Pod）→ **evict**（识别占用 Pod →
   `kubectl delete pod`）→ drain（等 fd 释放）→ disable/enable →
   verify → restore。占用识别：读 Pod 注解
   `hami.io/ppu-devices-to-allocate`（HAMi 分配的设备
   `<uuid>,<type>,<mem>,<cores>;`），UUID `<node>-<spec>-<idx>` 的
   idx 按布局注解 `bySpec[spec]` 声明序对齐到物理卡（与
   `device.go` Fit 同一映射），即 HAMi 调度的 Pod 会被精确驱逐；
   非 HAMi Pod（无注解）不在驱逐范围，其 fd 占用由 drain 的
   fd 释放检查兜底（120s 超时后 fail，人工介入）。日志留全
   审计记录（`evicting pod <ns>/<name> on cards [...]`）。

**边界**：不做 Pod 级实时响应（Pod Pending 不触发切分）——MIG 配置
是容量规划决策，切分需 cordon + 驱逐，秒级响应无意义；上游应以队列
   画像驱动 config（planner `--current` + 需求统计），或按计划窗口人工
   改 config。

## A.3 实例级 API：单 GI 排障重建（`recreate-mig`）

> ppu-smi 支持 GI/CI 实例级增删（810E 实测，2026-12-14），
> 语义与 `nvidia-smi` 两级模型同构。manager 变更集不使用实例级
> （整卡粒度已最优），实例级仅作为排障命令：单实例僵死/fd 泄漏时
> 不必整卡 disable 伤同卡邻居。

**API 矩阵**（`ppu-smi mig ...`，均需 root）：

| 命令 | 语义 | 备注 |
|---|---|---|
| `-lgi [-i 卡号]` | 列 GPU 实例（GI） | Name 带 `MIG ` 前缀；表格列间空格对齐，行首 `\|` 占 awk `$1` |
| `-lci [-i 卡号]` | 列计算实例（CI） | 先删 CI 才能删 GI（两级删除） |
| `-dci -i 卡 -gi g -ci c` | 删计算实例 | 实测：`Successfully destroyed compute instance ID 0` |
| `-dgi -i 卡 -gi g` | 删 GPU 实例 | GI 仍有 CI 时报 `is in use, please destory related compute instances` |
| `-cgi <档位>:<placement> -C -i 卡` | 指定位置创建 GI+CI | 如 `-cgi 4g48gb:0 -C -i 3`；`-C` 自动建 CI；不指定 placement 由驱动选 |
| `-r -i 卡` | 重置整卡实例 | 销毁性，等价整卡重建 |

**资源动态回收**：删 1 GI 后 allocatable 15s 内自动减 1
（28u 6→5 实测），placement 重建后恢复——排障期间不影响其他卡调度。

**排障命令**（`ppu-mig-ctl.sh recreate-mig <卡号> <gi-id>`）：

```bash
# 前置：fd 必须释放（命令会检查，被占则提示先 drain）
./ppu-mig-ctl.sh drain 2                    # 如 Pod 仍持有设备
./ppu-mig-ctl.sh recreate-mig 2 0           # 同档位原位重建 GI 0
./ppu-mig-ctl.sh verify                     # 三方核对
./ppu-mig-ctl.sh restore                    # uncordon + exporter
```

执行链：`-lgi`/`-lci` 解析档位与 placement → `-dci` 循环删 CI →
`-dgi` 删 GI → `-cgi <档位>:<placement> -C` 原位重建。同卡其他
GI 不动（810E 实测：`recreate-mig 2 0` 后 GI 4 邻居原样，GI 0
新 UUID `MIG-e6826af7-...`）。

## A.4 多节点：DaemonSet 化 + ConfigMap 档位（v3.9.4，810E 实测 2026-12-14）

> 多节点缺口收口（对标 NVIDIA MIG Manager 剩余差距）：
> **DaemonSet 化**——K8s 原生部署/自愈/滚动，取代逐台 systemd；
> **ConfigMap 档位**——集群级统一配置视图（NVIDIA ClusterPolicy
> 形态），节点 label 选档，替代逐台 annotate。
> 队列画像驱动（第 3 缺口）依赖 per-MIG 监控数据源，未实现。

**架构**：容器仅作启动器——`nsenter --target 1` 全宿主执行
manager（宿主 python3/kubectl/ppu-smi/fuser 原样可用；宿主
`gpu_exporter.service` 仍为厂商 systemd 服务，切分前后由 ctl 停启；
plugin 枚举已改 Pod 模式，manager 仅对存量 systemd 单元保留 restart
兜底）。鉴权不用 admin.conf（仅 master 有且 cluster-admin 过权）：
ServiceAccount + 手动 Secret 长效 token（K8s 1.24+ 不过期；本环境
v1.28.15），RBAC 限权 nodes/pods/configmaps。

**配置来源优先级**（`read_config`）：

1. node annotation `alibabacloud.com/ppu-mig-config`（直接需求
   串，调试/直配，语义同 §A.2）；
2. node label `alibabacloud.com/ppu-mig-config-profile=<档位>` →
   ConfigMap `kube-system/ppu-mig-config` 的 `data[<档位>]`
   （label 值不含 `=,/`，绕开 K8s label 值约束）；档位缺失 →
   显式 `error`（不静默）；
3. 都无 → `disabled`。

**部署**（master 跑一次，`scripts/ppu-mig-ds-deploy.sh`）：

```bash
# 前置：每台节点宿主 /root/ppu-test/ 已放 manager/planner/ctl 脚本；
#       节点本地已有 DS 镜像（见下"镜像"）
systemctl disable --now ppu-mig-manager 2>/dev/null || true  # 旧版双跑防护
bash ppu-mig-ds-deploy.sh                 # SA/RBAC/Secret/DS + kubeconfig
```

**档位使用**（集群级统一管理）：

```bash
kubectl -n kube-system create cm ppu-mig-config \
  --from-literal baseline='ppu=14,ppu-28u.4g48gb=4' \
  --from-literal training='ppu=12,ppu-28u.4g48gb=8'
kubectl label node <node> alibabacloud.com/ppu-mig-config-profile=training
# 切档 = 改 label；删档位 = 删 label（key- 幂等）
kubectl label node <node> alibabacloud.com/ppu-mig-config-profile=baseline
kubectl label node <node> alibabacloud.com/ppu-mig-config-profile-
```

**镜像**（内网仓库/离线环境）：内网仓库正式运行时镜像为
`registry.pubdev.cloud/ai-platform/hami-ppu-manager-runtime:v2.11.0-ppu.2`
（来源本地 `docker.io/library/hami-scheduler:ppu-test`，仅需完整
`nsenter`；拉取/部署映射见 [REGISTRY.md](REGISTRY.md)）。离线环境
docker.io/aliyun library 仓库均不可达（`pull access denied`/`i/o timeout`），
用节点本地镜像 + `imagePullPolicy: IfNotPresent`。810E 实测用本地
`docker.io/library/hami-scheduler:ppu-test`（ubuntu:22.04 base，
util-linux 完整版 nsenter）。镜像要求仅一条：带完整 `nsenter`
（util-linux）。多节点分发：

```bash
ctr -n k8s.io images export hami-scheduler.tar \
  docker.io/library/hami-scheduler:ppu-test
scp hami-scheduler.tar <worker>: && ssh <worker> \
  'ctr -n k8s.io images import hami-scheduler.tar'
```

**810E 实测记录**（单节点 1 副本 DS）：

| 场景 | 结果 |
|---|---|
| DS 部署 + nsenter manager 启动 | pod Running，logs 正常 |
| annotation 直配回归 | `applied config='ppu=12,...' (source=annotation)` ✓ |
| label=training + cm 档位 | `source=profile:training` 读链通 ✓ |
| label=baseline 切回 | `applied config='ppu=14,ppu-28u.4g48gb=4' (source=profile:baseline)`，converged 4==4==4 ✓ |
| 清理（label/cm/DS 删除） | 基线 14/4，exporter active ✓ |

**实锤与注意事项**：

1. **downward API 用 `spec.nodeName`**（所在节点名）——
   `metadata.name` 是 Pod 名（manager 会把 Pod 名当 node 查，
   `reconcile: disabled` 空转）；
2. **`kubectl annotate` 不支持 `--ignore-not-found`**——删除
   annotation 必须 `key-`（幂等），带该 flag 的命令静默失败导致
   annotation 残留（manager 优先级语义本身无误：残留 annotation
   正确压制 label 档位）；
3. **双跑冲突**：旧版 systemd 与 DS manager 同时 reconcile 同一 node
   ——DS 上线前 `systemctl disable --now ppu-mig-manager`；
4. 长效 token 文件 `/root/ppu-test/.ppu-mig-kubeconfig` 权限 600，
   RBAC 仅 nodes(get/patch) + pods(get/list/delete) +
   configmaps(get)。

## A.5 监控：`ppu-smi-exporter.py`（810E 实测 2026-12-14，v2 扩展 2026-12-21，v2.1 多机修复 2026-12-22）

> 官方 `ack-ppu-exporter` 在 810E 需 SONAME patch 三坑才能跑（见
> §C.13），且**无 MIG 实例维度**。v2 已扩展自研 exporter 覆盖官方
> 全部指标族并超出（605 行/33 族 vs 官方 533 行/31 族），**单套
> 部署替代官方**，官方 probe 仅留作对照。

`scripts/ppu-smi-exporter.py`：python3 标准库零依赖（810E 系统
python3.6 兼容），Prometheus 文本格式，`:9402/metrics`。

**v2 三层采集架构**（各层独立 TTL 缓存 + 锁，互不阻塞）：

| 层 | 数据源 | TTL | 内容 |
|---|---|---|---|
| 快变 | `--query-ppu` csv（16 字段批量） | 15s | 温度/功耗/util/显存/SM 时钟/PCIe Gen+Width+Tx/Rx |
| 慢变 | `-q` 全卡解析，**按 PPU UUID 关联** csv 卡 | 60s | MEM 时钟/DRAM ECC（Volatile+Aggregate）/行重映射/退役页/Throttle Reasons |
| 分配 | `kubectl`（可选，缺失优雅降级） | 60s | node annotation `alibabacloud.com/ppu-mig-layout` + `ppu-mig-applied-config`（自研 plugin annotator 同源）+ **本节点** pod `hami.io/ppu-devices-allocated`（v2.1 起按 `spec.nodeName` 过滤） |

**指标面**（v2 实测 16 卡 = 605 行/33 族）：

| 指标 | 语义 | 810E 实测 |
|---|---|---|
| `ppu_up` / `ppu_card_count` | 采集健康/挂卡数 | 1 / 16 |
| `ppu_driver_info{driver,hggc,sdk}` | 版本三元组 | 2.1.1-rbd / 13.0 / 2.0.0 |
| `ppu_card_info{index,uuid,name,mig_mode}` | 卡信息 + MIG 开关 | 0/1 为 mig_mode=1 |
| `ppu_card_temperature_celsius` / `ppu_card_memory_temperature_celsius` | 整卡/显存温度 | 32-37 / 35-37 |
| `ppu_card_power_watts` / `ppu_card_power_limit_watts` | 整卡功耗/上限 | 65-99W / 400W |
| `ppu_card_utilization_percent` / `ppu_card_memory_utilization_percent` | 整卡/显存带宽利用率 | **MIG 卡 N/A 不输出**（驱动不暴露 per-GI util） |
| `ppu_card_memory_{used,total}_mib` | 整卡显存 | **MIG 卡 memory.used 为驱动占位值 1MiB**（不聚合实例显存，实例级走 `ppu-smi mig` 查询） |
| `ppu_card_{sm,mem}_clock_mhz` | SM/MEM 时钟 | 200 / 1800 |
| `ppu_card_pcie_link_{gen,width}` / `ppu_card_pcie_{tx,rx}_kbps` | PCIe 链路+吞吐 | 5 / 8 / 0-高负载有值 |
| `ppu_card_ecc_dram_{correctable,uncorrectable}_{volatile,aggregate}` | DRAM ECC 四元组 | 0 |
| `ppu_card_remapped_rows_{correctable,uncorrectable}` / `ppu_card_row_remap_failed` | 行重映射/失败标志 | 0 / 0 |
| `ppu_card_retired_pages_{single,double}_bit` | 退役页 | 0 |
| `ppu_card_clocks_throttle{reason}` | 8 种 throttle 原因逐条 0/1 | 空载卡仅 `idle=1` |
| `ppu_mig_instance_count{index}` / `ppu_mig_instance_info{card,profile,uuid,device}` | **MIG 实例维度（官方没有）** | 2 卡×2 实例 |
| `ppu_layout_device_info{device,card,numa,spec,gi}` | 节点设备布局（annotator 同源） | 18 设备 |
| `ppu_applied_config_devices{resource}` | 应用配置设备计数 | ppu=14 / ppu-28u.4g48gb=4 |
| `ppu_device_allocated{device,resource,pod,namespace}` | **pod→设备分配映射** | 2 条（35B MIG + 80B 整卡） |

**部署**（Pod/DS 模式，主路径，`ppu-smi-exporter-ds`）：

```bash
# 前置（每节点）：宿主 /root/ppu-test/ 放 ppu-smi-exporter.py +
# 受限 kubeconfig /etc/kubernetes/ppu-node.conf（NODE-ADD §C.0/C.3）；
# 宿主需有 kubectl（分配层未装可降级，仅硬件指标）
kubectl apply -f examples/ppu/ppu-smi-exporter-ds.yaml
kubectl -n kube-system rollout status ds/ppu-smi-exporter-ds --timeout=120s
kubectl -n kube-system logs -l app=ppu-smi-exporter --tail=20
# 安装即自检（启动首次采集失败则 ppu_up=0 + healthz 503）
curl -s localhost:9402/healthz                 # ok
curl -s localhost:9402/metrics | grep ppu_up   # ppu_up 1
```

> DS 以 hostPID+privileged `nsenter -t 1` 用宿主 python3 运行脚本，
> 并注入上述 `LD_LIBRARY_PATH`（HGGC/SDK 版本查询依赖 SDK 库，clean
> env 下为 N/A，810E 实锤）。旧版 systemd unit
> （`ppu-smi-exporter.service`）自 v2.11.0-ppu.2 起废弃，仅存量迁移
> 参考。

**参数**：`--port 9402`、`--ttl 15`（快变层）、`--slow-ttl 60`
（慢变+分配层）、`--ppu-smi`（默认 `/opt/pg1/ppu-smi/bin/ppu-smi`）、
`--kubeconfig`（默认 `/etc/kubernetes/admin.conf`，置空禁用分配层）、
`--node-name`（**v2.1 起默认本机 hostname**；显式传入优先）。分配层
依赖 PATH 里的 `kubectl`——纯监控节点无 kubectl 时自动降级（仅硬件
指标，无 layout/allocated，`ppu_up` 不受影响）。

**v2.1 多机修复**（2026-12-22 双节点实测发现，单机无感）：

1. **跨节点双计**（bug）：v2 分配层拉全集群 pod，多节点时每个
   exporter 都报他节点 pod → Prometheus 聚合重复计数。v2.1 起
   `kubectl get pods -A --field-selector spec.nodeName=<node>` 只读
   本节点。实测：新节点 pause pod → 新节点 exporter 报
   `ppu_device_allocated{pod=...}`，810E exporter 不报（隔离 ✓）；
2. **`--node-name` 自动检测在多节点下会抓错**（`get nodes -o name`
   取第一个=master），且该调用需要 `nodes list` 权限（受限 SA 易
   漏给导致静默降级）。v2.1 起默认 hostname（kubeadm 节点名=主机
   名），显式传参可覆盖；
3. **worker 节点无 `admin.conf`**：默认 kubeconfig 路径不存在 →
   分配层直接降级。Pod 模式 DS 已挂受限 SA kubeconfig
   `/etc/kubernetes/ppu-node.conf`（`systemd/ppu-node-rbac.yaml`
   一键创建 SA/RBAC，见 OFFLINE-INSTALL.md 节点组件安装节）。

**810E 实测记录**（v1：2026-12-14；v2：2026-12-21）：
16 卡全出；v2 首次快变+慢变采集 <2s 完成（-q 全卡实测远快于预期）；
UUID 关联 16/16（mem_clock 1800 全卡正确挂载）；MIG 卡
util/memory_used 语义如上表；80B 加载卡（P15）实测
`memory_used=90723MiB / mem_util=92%`；throttle 130 条
（16 卡×8 reason，空载全 `idle=1`）；分配层 2 条映射与
checkpoint 一致。v1 备份留于 `ppu-smi-exporter.py.v1`。

**对接**：Prometheus/ARMS 抓取 `node_ip:9402/metrics`；
与 §A.4 manager 协同——manager 切分后 exporter 无需重启
（ppu-smi 子进程按需拉起，结构变化下个 TTL 周期自动反映）。
慢变层 60s 粒度足够（ECC/重映射/布局均为分钟级变化）。

## A.6 PPU Pod 容器内设备访问 + 大模型部署（810E 实测 2026-12-16）

> **cgroup 设备放行（必配，否则 PPU Pod 全部 `driver is not
> loaded`）**：containerd CRI（1.6.32，cgroup v1 hybrid）默认设备白名单
> 不含 PPU 字符设备（major 235=alixpu 系、510=sep、511=ctl、
> 507=imex）；k8s device plugin 的 DeviceMounts 只做 bind mount、
> **不产生 devices.allow**（无 CDI）→ 容器内 `open("/dev/alixpu")`
> 恒 EPERM，ppu-smi/torch/vllm 报 "driver is not loaded"。
>
> **修复（两种形态，2026-12-17 实测验证）**：
>
> - **方式二（自研插件）**：**已内置**（`--cgroup-allow`，默认开）
>   ——插件每 2s 递归扫描 kubepods 容器 scope 幂等放行
>   （`devices.list` 已含首个 major 或 `a *:*` 特权 scope 即跳过），
>   无需部署脚本；实测端到端通过（脚本版停用后 probe Pod 纯内置
>   版放行，`alloc test ok: True`）；majors 可经
>   `--cgroup-allow-majors` 调整；
> - **方式一（官方插件）**：官方插件无此能力，**需补配宿主守护**
>   `scripts/ppu-cgroup-allow.sh`（systemd `ppu-cgroup-allow.service`），
>   兼自研插件的手工兜底：
>
> ```bash
> cp scripts/ppu-cgroup-allow.sh /root/ppu-test/
> install -m 644 scripts/ppu-cgroup-allow.service /etc/systemd/system/
> 旧版 systemd 形态节点（`ppu-cgroup-allow.service`）仅存量迁移参考：
> systemctl daemon-reload && systemctl enable --now ppu-cgroup-allow
> ```
>
> 注：HAMi webhook 拒绝"privileged + 隔离设备资源"组合（硬编码，见
> pkg/scheduler/webhook.go），不能给 PPU Pod 开 privileged 绕过；
> cgroup v2 节点（BPF 设备过滤）不需要本守护。

**大模型部署示例**（Qwen3-Next-80B-A3B-Instruct-AWQ-4bit，vllm
0.27.0 + PPU SAIL kernel，810E 单卡 96GB 实测通过）：

1. 镜像 `registry.pubdev.cloud/ai-platform/asllm-ppu:2.2.1-post.qwen4.devel-pytorch2.13.0-ubuntu24.04-sail2.2.0-cuda13.0-sglang0.5.22-vllm0.27.0-py312`
   （本地别名 `asllm:qwen4-devel`；内网部署映射见 [REGISTRY.md](REGISTRY.md)；
   OSS `oss://jefft/images/asllm_2.2.1-post.qwen4.devel-...tar`，
   `ctr -n k8s.io images import` 后打短 tag）；
   模型权重 `oss://jefft/modelsTest/`（ossutil，hosts 指
   `173.197.64.27`，AK 见厂商文档）；
2. Pod 清单参考 `examples/qwen3next-80b-a3b-awq-pod.yaml`：
   `hostNetwork`+`hostIPC`（对齐官方 compose 的 net=host/ipc=host）、
   hostPath 挂模型盘、请求 `alibabacloud.com/ppu: "1"`（整卡 96GB；
   MIG 48GB 实例装不下 46GiB 权重）、hostPath 补挂
   `/dev/alixpu-caps{-imex-channels,}` 与 `/dev/alixpu_sep`；
3. 引擎注意：**sglang 0.5.22 对该模型的 per-expert packed AWQ 权重
   remap 缺失**（`KeyError: experts.w2_weight`），**用 vllm**——
   PPU 专属 kernel 自动启用（SAIL PLA FlashQLA GDN prefill +
   PPU_DEEPGEMM WNA16 MoE + FA3）；
4. 加载链（实测约 14 分钟：权重 100s + torch.compile 105s + graph
   capture/warmup）：KV cache 39.65GiB=137 万 tokens（8K ctx 并发
   167x），`/health` 200 后 `/v1/chat/completions` 冒烟通过
   （服务卡 pwr 155W、显存 88.6/96GB）。

### A.6.1 多卡/MIG 部署矩阵（810E 实测 2026-12-16/17 两轮）

| 部署形态 | 结果 | 关键点 |
| --- | --- | --- |
| 单卡 96GB（ppu=1, tp=1） | ✅ 推荐基线 | KV 39.65GiB/137 万 tokens |
| 双卡 tp=2（ppu=2） | ✅ 可行 | **必设 `NCCL_SOCKET_IFNAME=lo`**（见下） |
| 单 MIG 实例（ppu-28u.4g48gb=1） | ✅ 可行 | 35B-A3B-INT8 35.73GiB 进 48GB，~110 tok/s |
| 多服务并发（每 Pod 1 实例） | ✅ 推荐 | 3 Pod 并发实测（含同卡双实例各绑 1 Pod），互不串扰 |
| 双 MIG 聚合 tp=2（单进程） | ❌ 不可行 | 堵点一：CVD 解析器 MIG 终结符（见下速查） |
| 双 MIG 聚合 tp=2（sglang 多机模拟） | ❌ 不可行 | 堵点二：PCCL 集合通信不支持 MIG 实例（见下） |

**双卡 tp=2 要点**（示例 `examples/qwen3next-awq-tp2-pod.yaml`）：

1. **必设 `NCCL_SOCKET_IFNAME=lo`**（单机多卡场景）。810E 有
   8 个网卡（lo/bond0/bond1-5/cni0），NCCL/pccl bootstrap 自动
   探测网卡会**挂死**（无超时、无日志，kill 后进程难清、
   需强删 Pod 等 kubelet 多轮重试）。设 lo 后 pccl
   `ncclCommInitRank` 秒级完成；
2. pccl（NCCL 兼容 wrapper，`/usr/local/pccl/nccl_wrapper/`）
   自动建立 P2P 直连（`Symmetric VA size=96GB`），两卡各
   ~91.6GB 显存、200W；
3. HAMi 调度无感（`ppu: 2` 两张整卡，`--tensor-parallel-size 2`
   与容器内可见设备数一致即可）。

**双 MIG 聚合结论（80B-AWQ 46GiB 不可行，2026-12-17 三轮实锤）**：

- **堵点一（CVD 解析器，单进程路径）**：`CUDA_VISIBLE_DEVICES` 的
  MIG 条目是"终结符"——MIG 打头则只取该 MIG、其后忽略；MIG 不打头
  则只取 MIG 前的设备列表、MIG 及之后全截断。任何组合下 MIG 实例
  无法与任何其他设备共存于同一 CUDA 设备列表（`device_count()`
  上限 = MIG 前设备数）——15 case 矩阵实测（速查表见下）；
  **第三轮复测（厂商精确 cap 挂载，见 A.6.2）仍复现**：
  `CVD=MIG-<uuidA>,MIG-<uuidB>` + 每实例精确 cap →
  `device_count()=1`——**与设备挂载方式无关，纯软件层解析行为**；
- **堵点二（PCCL，多进程路径）**：即使以 sglang 多机模式模拟双节点
  绕过堵点一（2 进程各绑 1 个 MIG-uuid，清单
  `examples/ppu/qwen4-35b-mig2-tp2-pod.yaml`），PCCL 也不支持
  MIG 实例间集合通信——同卡 2 实例 `Duplicate PPU detected`
  直接拒绝建组；跨卡 2 实例 `ncclCommInitRank` 假成功（Init
  COMPLETE）后**首个 broadcast kernel 死锁**（PCCL RAS 诊断
  `12 invalid conn type(s)`，dump 在 `/root/.pccl/analyze/`）。
  对照：同版本 PCCL 跨卡双**整卡** tp=2 完全正常——缺陷特定于
  MIG 实例的 transport 建立；
  **第三轮复测（跨卡双进程 all_reduce，精确 cap/全量挂载两种
  方式均测）定位更深一层**：`NCCL_DEBUG=INFO` 下 PCCL 打
  `WARN Failed to get remote device type`
  （`check_items.cc:87 pcclGetPpuDevInfo`）——**PCCL 对端发现
  按整卡查询，MIG 实例查不到对端类型** → 通道协商失败 →
  rank0 假成功（all_reduce 返回本地值）/ rank1 死等。**与 cap
  挂载方式无关**；
- **堵点三（2026-12-24 第四轮双节点实测新增，跨机整卡场景）：
  MIG mode 卡存在即破坏跨机整卡 PCCL 集合通信**：节点任一卡
  处于 MIG mode（**无进程、不在通信组**）时，跨机整卡 TP/PP
  的 PCCL ring build 后**首个集合通信 kernel 即 hang**（RAS
  `kernel begins at 0 may hang in polling`，4 rank 中 1
  rank hang、communicator 数据只到 2/4 rank）；或 worker
  pynccl `all_reduce` 直接崩 "NCCL error: unhandled system
  error"。机制：PCCL 初始化扫节点全部 16 卡建全局 ring
  graph，任一 MIG 化卡断链——与堵点一/二不同场景（那两个是
  MIG 实例自身通信；本条受害的是**整卡**跨机通信）。决定性
  实验链：TP4 跨机（16 卡全整卡）成功 53.5 tok/s → MIG 恢复
  （双节点 PPU 0/1 MIG 化）后三连败：删 MIG pod 无效（与进程
  无关）→ node2 全 disable + node1 PPU0 disable 仍挂（**单卡
  MIG 残留即断链**，kernel 0 hang）→ node1 PPU1 也 disable
  （16 卡全整卡）成功（热态 2.23s/57.4 tok/s）。
  **规则：参与跨机 TP/PP 的节点禁开 MIG mode**
  （`ppu-smi -i N -mig 0`，disable 前先
  `systemctl stop gpu_exporter`）；单机 MIG pod 独立推理
  （TP=1）不受影响；**重启保护**：`alixpu-mig-manager.service`
  （oneshot，开机跑 `gpu-agent apply`，读
  `/etc/alixpu-mig-manager/config.yaml` custom-config——实测
  双节点均全 16 卡 `mig-enabled: false`）主动清 MIG mode 与
  实例，重启自然回整卡不残留（根因详见 C.10）；
- **堵点一/二修任一即可解锁双 MIG 聚合**（厂商侧，详见问题报告
  `PPU-MIG-MULTI-DEVICE-ISSUE.md` v1.4；
  堵点二新证据建议补入 v1.5：PCCL `pcclGetPpuDevInfo` 不支持
  MIG 实例对端发现；**堵点三建议补 v1.6**：整卡跨机场景受
  MIG mode 卡拖累，PCCL 全局 ring graph 未排除 MIG 化卡）；
- **MIG 半卡适用边界**：≤43GB 模型单实例部署 + **多服务并发
  （每 Pod 1 实例，当前推荐模式）**，但**所在节点禁参与跨机
  TP/PP（堵点三）**。80B 级权重请用整卡 96GB
  （单卡或 tp=2 双卡）。

**CVD 解析语义速查（15 case 矩阵实测，ppu-smi v1.31 / asllm 2.2.1）**：

| `CUDA_VISIBLE_DEVICES` | 实际生效 |
| --- | --- |
| `MIG-<uuid>` | 该 MIG 实例（唯一正确用法） |
| `MIG-<uuid>,<任何>,…` | **只 `MIG-<uuid>`**（MIG 条目=终结符，其后全忽略） |
| `4,2,MIG-<uuid>,…` | **只 PPU4,PPU2**（MIG 前定稿，MIG 及之后截断） |
| `GPU-<uuid>` | 整卡 uuid 绑定（前缀是 `GPU-`，多条目可 count=2） |
| `PPU-<uuid>` | **无效**（count=0，勿用） |

含义：多实例请求（`ppu-28u.4g48gb: 2`）的 Pod 被注入
`CUDA_VISIBLE_DEVICES=MIG-<uuid1>,MIG-<uuid2>`，当前驱动下**实际
生效第 1 个实例**（第 2 个待 CVD 解析修复后自动生效，插件注入
逻辑前瞻正确无需改）；应用侧如需感知全部实例可读
`PPU_MIG_VISIBLE_DEVICES`。

### A.6.2 MIG 实例精确 cap 挂载（厂商方式，810E 实测 2026-12-17）

厂商给的 MIG 实例容器挂载方式（M890P 示例）：

```bash
docker run --device /dev/alixpu_ppu0 \
  --device /dev/alixpu-caps/alixpu-cap769 \
  --device /dev/alixpu-caps/alixpu-cap1281 \
  --device /dev/alixpu --device /dev/alixpu_ctl --rm -it <img>
```

要点：**每个 MIG 实例有专属 cap 设备**（两池各一），容器精确
挂载本实例的 cap 即可，**不必挂整个 `/dev/alixpu-caps` 目录**
（挂目录=所有实例的 cap 全可见，失去实例级隔离）。

**810E cap↔实例映射（双实例布局实测）**：

| MIG 实例 | 第一池 cap | 第二池 cap | 编号（hex） |
| --- | --- | --- | --- |
| PPU0-GI0 | `alixpu-cap256` | `alixpu-cap16640` | 0x100 / 0x4100 |
| PPU0-GI4 | `alixpu-cap257` | `alixpu-cap16641` | 0x101 / 0x4101 |
| PPU1-GI0 | `alixpu-cap1280` | `alixpu-cap17664` | 0x500 / 0x4500 |
| PPU1-GI4 | `alixpu-cap1281` | `alixpu-cap17665` | 0x501 / 0x4501 |

编号规律：第一池 `0x<PPU 基址（0x100/0x500）×10 + GI 序>`、
第二池 `0x4000 + 第一池编号`；MIG 切分时驱动自动创建
（`ls -la /dev/alixpu-caps/` 按时间可辨归属）。
M890P（厂商示例 cap769=0x301/cap1281=0x501）编号规律不同，
以实际 `ls` + 实测 alloc 为准。

**MIG 容器最小设备集**（810E 单实例 alloc 实测）：
`/dev/alixpu_ppu<N>` + 本实例 2 个 cap + `/dev/alixpu` +
`/dev/alixpu_ctl`。**无需** caps 目录、imex、sep。

**cgroup 注意**：
- `docker/nerdctl --device` 是**精确 minor 放行**（如
  `--device /dev/alixpu` → `c 235:0`），bind mount 进来的目录
  里的 cap 设备**不会自动放行**——手工容器要么逐 cap `--device`，
  要么加 `--device-cgroup-rule "c 235:* rwm"`；
- **k8s Pod 无此问题**：自研插件内置 cgroup allow 写的是
  `c 235:* rwm`（整 major），cap 设备全在 major 235，天然覆盖
  （`cgroup_allow.go`，无需为 cap 更新代码）。

**定位**：这是 MIG 实例级设备隔离的正确部署姿势（每实例只见
自己的 cap），供手工容器/排障用；**k8s 路径挂 caps 目录 +
CVD 绑定已够用**（目录内他实例 cap 可见但 CVD 不绑不读）。
**注意：精确 cap 挂载不解锁多 MIG 通信**——堵点一/堵点二在
厂商精确方式下均复现（见 A.6.1 堵点结论第三轮复测）。


## A.7 可观测性：对接 HAMi 官方指标族（810E 实测 2026-12-21）

> 对齐官方口径（project-hami.io "可观测性"）：**分配视图**
> （scheduler `:9395`，NodePort/svc `:31993`）+ **使用视图**
> （节点 exporter，即 §A.5——等价于官方文档里 "DCGM Exporter
> 补物理计数器" 的角色）。PPU 无 HAMi-Core（裸设备直通+MIG
> 硬隔离），使用视图的 per-container 指标（`hami_vgpu_*_used_*`）
> 天然不适用；独占模式下容器↔设备 1:1，分配视图+exporter
> 设备级指标已覆盖可观测需求。

### 分配视图接入机制（无需 register annotation）

PPU 后端与其他 13 种硬件路径不同：**不读**
`hami.io/node-<type>-register` annotation，而是
`GetNodeDevices` 直接解码 `node.Status.Allocatable`（k8s 标准
device plugin 资源上报）+ layout annotation（卡归属/NUMA）。
容量档案天然同步，register annotation 这层**不需要部署**。

**本次补齐的份额记账**（此前 annotation 第 3/4 段为 `0,0`，
官方指标族全部显示未分配）：

| 改动（`pkg/device/ppu/device.go`） | 作用 |
|---|---|
| `GetNodeDevices` 填 `Devcore: 100` | `hami_gpu_core_limit_ratio=100`（独占算力百分比，nvidia Totalcore=100 同款约定） |
| `Fit` 输出 `Usedmem/Usedcores`（=设备全量） | annotation 变 `...,49152,100`；`hami_vgpu_memory_allocated_bytes`/`core_allocated_ratio` 非零 |
| `AddResourceUsage` 累加 `Usedmem/Usedcores` | `hami_gpu_memory_allocated_bytes`/`shared_count`/`allocated_ratio` 非零（15s register 周期叠加） |

### 整卡显存依赖 node label（810E 物理机必打）

整卡 `Devmem` 读 `aliyun.accelerator/ppu_mem` label（阿里云
ECS 环境自动打，物理机没有）：

```bash
kubectl label node <node> aliyun.accelerator/ppu_mem=98304MiB --overwrite
```

**两个坑（实测）**：
1. label 缺失时整卡 `memory_limit/allocated_bytes=0`（MIG 不受
   影响，spec 名自带显存）；MIG pod 的 `vgpu_memory_allocated`
   正常而整卡 pod 为 0 即此因。
2. `CheckHealth` 的重注册 fingerprint 只含 allocatable +
   `layout@updatedAt`，**不含 label**——而 annotator 在布局
   未变时**跳过 patch**（UpdatedAt 冻结），所以补打 label 后
   等待是无效的；**重启 plugin 触发 allocatable 变化**（实测
   45s 内生效，Pod 模式 `kubectl -n kube-system rollout restart
   ds/ppu-mig-device-plugin-ds`（旧版 systemd 节点
   `systemctl restart ppu-mig-device-plugin`），运行中 pod 不受影响）；
   此后调度的 pod 才携带全量份额（旧 annotation 不自愈，需重新调度）。

### 验收（810E 实测输出）

```text
# 容器级（pod 调度后立即可见）
hami_vgpu_memory_allocated_bytes{device_uuid="...-ppu-28u.4g48gb-1",pod="qwen4-35b-..."} 5.1539607552e+10
hami_vgpu_core_allocated_ratio{...} 100
# 设备级（下一个 15s register 周期后）
hami_gpu_memory_limit_bytes{device_type="ppu-28u.4g48gb",...} 5.1539607552e+10
hami_gpu_core_limit_ratio{device_type="ppu"} 100
hami_gpu_shared_count{...} 1    hami_node_gpu_memory_allocated_ratio{...} 1
# 释放（pod 删除后 1-2 个周期回落为 0）
```

设备级指标有 ~15-30s 滞后（register 周期叠加），容器级即时。

### 抓取与面板

- **scheduler**：svc `hami-scheduler:31993`（ClusterIP 实测可达；
  本机 NodePort 31993 实测 refused——单节点 kube-proxy 转发
  问题，外部抓取建议 port-forward 或修 NodePort）；
- **exporter**（使用视图/硬件维度）：`node_ip:9402/metrics`
  （§A.5 v2，33 族）；
- **Prometheus Operator 抓取（2026-12-25 实测）**：kube-prometheus-stack +
  `examples/ppu/ppu-monitoring-servicemonitor.yaml`，步骤与 20/20
  Targets 验收见 §A.9；
- Grafana 导入 HAMi 官方 dashboard（PromQL 以 `hami_` 指标为
  查询，PPU 设备经 `device_type="ppu*"` 过滤自然出现）；
  HAMi WebUI 同批指标；
- 旧格式 pod（份额 `0,0`，本修复之前调度）在重新调度前显示
  未分配——`hami_gpu_shared_count` 仍正确（Used 计数独立于份额）。


## A.8 离线交付链：合并源码 → 制品 → 镜像 → helm 离线包（810E 实测 2026-12-22）

> 入口文档 `charts/hami/OFFLINE-INSTALL.md`（面向目标环境运维）；
> 镜像构建定义 `docker/Dockerfile.offline`；本节记录**构建过程与
> 810E 实测坑**，供下次发版复现。
>
> **v2.11.0-ppu.2 变更（2026-12-24）**：节点级组件改为 **Pod 形态**
> （plugin/exporter 全部 DS 化，离线包不再含 systemd 二进制安装；
> `bin/` 与 `ppu-node-components` 旧结构废弃），安装入口为包内
> `install.sh`（import 镜像 → 放脚本 → apply DS）。主镜像
> `hami:v2.11.0-ppu.2`（00e346dd，含上游 #3882 MIG Filter 缓存
> 修复）。迁移 SOP 与实测坑见 `NODE-ADD.md` §C.14。
>
> **v2.11.0-ppu.2 交付刷新（2026-12-25）**：
> - 节点级组件镜像 `hami-ppu-device-plugin:v2.11.0-ppu.2`（buildkit
>   Dockerfile 正规构建，非 commit 法；镜像 sha256
>   `728ced80…394a7b`；内嵌改名二进制 + ppu-smi sdk）；
> - 离线包 `ppu-node-components-v2.11.0-ppu.2.tgz`（318M，333,042,164
>   字节，sha256 `a18c52b2…124a09`，2026-12-28 重打包）已含新镜像 tar
>   + 新 DS manifests + 宿主脚本（manager Pod 模式兼容 / ctl / exporter）
>   + `install.sh`（ctl 安装到 `/root/ppu-test/` 并软链
>   `/usr/local/bin/`）；
> - `/root/hami-dist/hami-offline-v2.11.0-ppu.2/` 的 `values-ppu.yaml`
>   已修正 `imageTag: v2.11.0-ppu.2`（此前误留 ppu.1）；
> - 本地 `dist/hami-ppu-device-plugin-v2.11.0-ppu.2.tar`（320M，sha256
>   `dfc623dd…a186b4`）为最终新组件镜像导出 tar；`dist/hami-offline-v2.11.0-ppu.1/`
>   保留为历史版本；
> - **2026-12-28 内网镜像仓库交付**：`registry.pubdev.cloud/ai-platform`
>   已推 `hami-ppu:v2.11.0-ppu.2`、`hami-ppu-device-plugin:v2.11.0-ppu.2`、
>   `hami-ppu-manager-runtime:v2.11.0-ppu.2` 与 Helm
>   `hami-ppu:2.11.0-ppu.2`，并纳入 `asllm-ppu` 推理镜像（首次推送完成
>   后生效）；完整 tag/digest/部署方式固化在 [REGISTRY.md](REGISTRY.md)。

### 产物（dist/hami-offline-v2.11.0-ppu.1/，302MB）

| 文件 | 内容 |
|---|---|
| `hami_v2.11.0-ppu.1.image.tgz`（242M） | `docker.io/projecthami/hami:v2.11.0-ppu.1`（chart upstream 默认完整名，import 后免 retag） |
| `hami-2.11.0.tgz`（69K） | 官方 chart 2.11.0 原样（参数化安装） |
| `values-ppu.yaml` | imageTag + 关 nvidia DS（无 libvgpu） |
| `bin-amd64.tgz`（61M） | scheduler/vGPUmonitor/remoteGPUmonitor/nvidia-device-plugin（systemd 场景） |
| `OFFLINE-INSTALL.md` + `SHA256SUMS` | 安装步骤 + 完整性 |

### 构建流程（离线 810E）

```bash
# 0) 源码：本地 git archive HEAD → scp → 解压（远端非 git 树）
# 1) 依赖：受限网 goproxy.cn 可达（goproxy.aliyun.com/mirrors 被 DNS 白名单挡），
#    上游合并引入 7 个新模块（go-nvml/nvlib/nvidia-container-toolkit/
#    kube-scheduler v0.37.4/ginkgo/gomega），首次构建需联网拉一次
export GOPROXY=https://goproxy.cn,direct
# 2) 制品：make all VERSION=v2.11.0-ppu.1 REVISION=<git-short>（远端非 git
#    树必须显式传 REVISION，否则 rev-parse 失败）
# 3) 镜像：nerdctl commit 法（见下坑 2）
# 4) 导出：nerdctl save -o ... docker.io/projecthami/hami:v2.11.0-ppu.1
# 5) chart：helm package charts/hami（远端 helm 3.16.3）
```

### 实测坑（离线镜像构建）

1. **官方 Dockerfile 不可用**：多阶段需 golang/cuda-devel base（按
   digest 拉 docker.io，受限网不可达）+ libvgpu submodule 编译（cuda
   环境）——离线机走 `make all`（宿主 go）+ nerdctl 组装；
2. **buildkitd resolve 死锁**：`nerdctl build` 即使 base 本地存在
   也去 registry-1.docker.io 拉 metadata（i/o timeout）——改用
   **commit 法**：`run --entrypoint sleep` 起载体 → `cp` tar →
   `exec` 解压/软链 → `commit --change ENTRYPOINT`；
3. **nerdctl 三连坑**：exec 是 argv 直传（glob 不展开，`chmod
   /path/*` 要包 `sh -c`）；cp 一次一个源（多文件先打 tar）；
   载体自带 ENTRYPOINT 时 `run img sleep N` 的 sleep 是**追加
   args**，必须 `--entrypoint sleep` 覆盖；
4. **软链进 /usr/local/bin**：commit 无法设 ENV（change 仅支持
   CMD/ENTRYPOINT），chart 的裸命令 `scheduler`/`nvidia-device-
   plugin` 靠载体的默认 PATH——把 /k8s-vgpu/bin 软链到
   /usr/local/bin 一举两得（官方硬编码路径 `/k8s-vgpu/bin/vgpu-
   init.sh` 与裸命令都可用）；
5. **entrypoint.sh 的 `exec "$@"`**：无命令时报 cannot execute 是
   官方同款行为——k8s 部署时 chart 的 `command:` 覆盖镜像
   ENTRYPOINT，不经过 entrypoint.sh，无需处理；
6. **镜像名对齐**：导出前 retag 成 chart 默认完整名
   `docker.io/projecthami/hami:<tag>`，目标环境 `ctr -n k8s.io
   images import` 后零操作（pullPolicy IfNotPresent 本地命中）。

### 镜像验证锚点（v2.11.0-ppu.1）

- `scheduler --help` 正常（`kubernetes vgpu scheduler`）；
- `which scheduler nvidia-device-plugin vGPUmonitor` 全命中
  /usr/local/bin 软链；
- ldflags 版本注入：`version.version=v2.11.0-ppu.1 /
  revision=<git-short>`；
- 已知边界：无 libvgpu.so（nvidia HAMi-Core 不可用，见
  OFFLINE-INSTALL.md"已知边界"）。

## A.9 监控接入：kube-prometheus-stack + ServiceMonitor（810E 实测 2026-12-25）

> 目标：双节点 PPU 集群补齐 Prometheus 监控（分配视图 + 设备视图）。
> chart：`kube-prometheus-stack-58.1.0`（appVersion v0.73.0，来源
> `prometheus-community/helm-charts` releases 资产，sha256
> `6e854c313a790d5e10ff2897c2a98f22c08fadcaa5b441e961cfbd59aba9c849`）；
> Grafana 关闭（docker.io 不可达），镜像全部离线预置。

### 安装（810E helm 3.16.3）

```bash
# 1) chart + override：/root/kube-prometheus-stack-58.1.0.tgz、/root/kps-values-override.yaml
#    关键值：grafana.enabled=false；prometheus.service NodePort 30090；
#    prometheusSpec.retention=7d / retentionSize=20GB；
#    serviceMonitorSelectorNilUsesHelmValues=false（渲染后 selector {}）；
#    kubeControllerManager/kubeScheduler/kubeEtcd/kubeProxy.enabled=false（kubeadm 仅监听 127.0.0.1）；
#    defaultRules.create=false
helm install kps /root/kube-prometheus-stack-58.1.0.tgz -n monitoring \
  --create-namespace -f /root/kps-values-override.yaml --timeout 10m --wait

# 2) 接入 HAMi scheduler 与 ppu-smi-exporter
kubectl apply -f examples/ppu/ppu-monitoring-servicemonitor.yaml
```

**离线镜像清单**（双节点 `ctr -n k8s.io images` 预置）：
- quay：`prometheus:v2.51.1`、`alertmanager:v0.27.0`、`node-exporter:v1.7.0`、
  `prometheus-operator:v0.73.0`、`prometheus-config-reloader:v0.73.0`；
- `registry.k8s.io/ingress-nginx/kube-webhook-certgen:v20221220-controller-v1.5.1-58-g787ea74b6`；
- `registry.k8s.io/kube-state-metrics/kube-state-metrics:v2.12.0`：810E 直连
  registry.k8s.io 仅约 33 KiB/s、node2 直连超时，改走 DaoCloud 镜像
  `m.daocloud.io/registry.k8s.io/...`（约 32s/12MB）拉取后 `ctr images tag`
  回 chart 默认名；`registry.aliyuncs.com/google_containers` 无该 tag（404）。
  810E 本地 `registry.aliyuncs.com/google_containers/kube-webhook-certgen:v1.6.9`
  可作备选，但 chart 精确 tag 已由 DaoCloud 拉齐。

**ServiceMonitor 清单**（`examples/ppu/ppu-monitoring-servicemonitor.yaml`）：
- `kube-system/hami-scheduler-metrics`：selector
  `app.kubernetes.io/component=hami-scheduler` +
  `app.kubernetes.io/name=hami`，endpoint port 名 `monitor`（31993→9395），
  path `/metrics`，30s；
- `kube-system/ppu-smi-exporter` Service（ClusterIP 9402，selector
  `app=ppu-smi-exporter`，Endpoints 为两节点 `:9402`）+ ServiceMonitor
  （selector `app.kubernetes.io/name=ppu-smi-exporter`，port 名 `metrics`）。

### 验收（810E 实测）

```text
kubectl -n monitoring get pods
prometheus-kps-kube-prometheus-stack-prometheus-0   2/2 Running
alertmanager-kps-...-alertmanager-0                  2/2 Running
kps-kube-prometheus-stack-operator-...               1/1 Running
kps-kube-state-metrics-...                           1/1 Running
kps-prometheus-node-exporter-*                       1/1 Running ×2
# 20/20 active Targets UP（含 hami-scheduler、ppu-smi-exporter ×2）
curl http://173.197.233.45:30090/-/healthy
# Prometheus Server is Healthy.
# PromQL：hami_gpu_core_allocated_ratio → 32 series；ppu_up → 2 series (=1)；
#        ppu_card_count → 2 series (=16)
```

> scheduler 暴露指标名为 `hami_gpu_*` / `hami_vgpu_*` / `hami_node_*` /
> `hami_scheduler_*`（非 GPUDevice* 旧名）；`hami_host_gpu_utilization_ratio` 与
> `hami_host_gpu_memory_used_bytes` 属运行时使用视图指标，PPU 侧由
> ppu-smi-exporter 的 `ppu_*` 指标覆盖（中台 `HAMI_RUNTIME_VENDORS` 已包含
> `ppu`，按设备级指标提供使用视图，无容器级指标时返回 allocation-only 语义）。

### 中台暴露（待新增端口映射）

- NodePort `30090` 目前仅节点内可达；公网 `121.11.248.40` 现有开放映射仅
  58023/8867（node1：SSH / kube-apiserver socat）与 58022/8866（node2：
  SSH / sglang），无 Prometheus 可用映射。需新增映射
  `121.11.248.40:<空闲公网端口> → 173.197.233.45:30090`（建议公网侧也用 30090）。
- 映射就绪后，在 dev 中台配置 `monitor.outbound.allowlist`（须保留现有
  `10.0.0.0/8`、`172.29.0.0/16` 并加入 Prometheus 入口 IP，避免非空白名单
  误伤已有集群）与集群「真武810E」的 `prometheus_monitor_source`
  （endpoint `http://<公网入口>:<端口>`，auth none），再触发组件巡检刷新
  （库内快照仍停留在旧提示“缺少依赖组件：HAMi Device Plugin”，实际 DS
  label 已为 `hami-ppu-device-plugin`）。

# 附录 B：离线/受限环境准备

1. **K8s 组件**：`mirrors.aliyun.com` 的 rpm 包与
   `registry.aliyuncs.com` 镜像可正常访问；完全离线时在有网机器
   `yumdownloader --resolve` 导出 rpm、`ctr image pull/export` 导出
   镜像（pause、kube-apiserver、kube-controller-manager、
   kube-scheduler、kube-proxy、etcd、coredns、HAMi 全套）。
2. **官方插件镜像**（方式一）：`registry-cn-wulanchabu.ack.aliyuncs.com`
   为 ACK 专用仓库，从任一可达 ACK 集群导出后 `ctr image import`。
3. **自研插件编译**（方式二）：Go 编译机需能访问
   `goproxy.cn`（或 `GOPROXY=off GOFLAGS=-mod=vendor` 配合
   `go mod vendor` 预下载）。

# 附录 C：常见问题与排障

### C.1 节点 PPU 资源归零 / Pod 报 `Insufficient ppu`

```bash
# 方式二（Pod/DS 模式）：查 plugin Pod 自愈日志
kubectl -n kube-system logs -l app.kubernetes.io/component=hami-ppu-device-plugin \
  --tail=200 | grep -E "re-regist|exited|channel full"
# 旧版 systemd 节点：journalctl -u ppu-mig-device-plugin --since -10m | grep ...
```

- 日志出现 `ListAndWatch ... exited; re-registering` 后数秒资源
  恢复 = **正常自愈**（v2.1 watchdog），无需处理。
- 持续归零：确认 plugin DS Pod Running（`kubectl -n kube-system get
  pods -l app.kubernetes.io/component=hami-ppu-device-plugin`）、
  `ppu-smi -L` 正常、kubelet 正常；仍异常则
  `kubectl -n kube-system rollout restart ds/ppu-mig-device-plugin-ds`
  强制刷新（旧版 systemd 节点用 `systemctl restart
  ppu-mig-device-plugin`）。
- 方式一：确认官方 DS Pod 正常（`kubectl -n kube-system get pods -o wide | grep ppu`）。

### C.2 MIG Pod Pending

```bash
kubectl describe pod <pod> | tail -5
```

- `insufficient alibabacloud.com/ppu-<spec>`：规格未切分（附录 A）
  或规格不在 HAMi `customresources`（改 values 后 `helm upgrade`）。
- `resource ... not found`：上报插件未运行或无该规格实例——查节点
  Allocatable。

### C.3 Pod 卡 Pending 数十秒

大概率在等**节点锁**（同节点刚发生过一次 PPU bind）。等待即可；
吞吐敏感调小 `scheduler.nodeLockExpire`。

### C.4 整卡 Pod 分到 MIG 卡 / 混布异常

方式一（官方插件）的已知限制：整卡清单不剔除 MIG 卡。切 MIG 前先
删除官方插件 DS，或改用方式二（接管模式自动剔除）。方式二下仍异常
则确认插件以 `--report-whole-cards` 运行且官方 DS 已删。

### C.5 MIG 操作报设备占用

`fuser /dev/alixpu_ppu<N>` 查持有者；按附录 A ①②③ 释放后重试。

### C.6 官方插件日志 `error getting mig device name handle: Not Found`

810E 机型命中官方插件 MIG 枚举缺陷（MIG device 层 HGML API 缺失）。
此机型请用**方式二**；MIG 不可用期间整卡调度不受影响。

on 字段），
旧调度器忽略不识别的注解内容即可，无需清理。

### C.7 调度可解释性与告警事件（v3.8 起）

调度器对每次 PPU 分配打两行日志（`kubectl logs -n kube-system
deploy/hami-scheduler -c vgpu-scheduler-extender`）：

```text
Fit dispatch  pod=... branch=spread  candidates=2 hasCardInfo=true gpuPolicy="spread" nums=1 cards=[...]
Fit picked    pod=... branch=spread  picked=[...-1@0] score=0 hint="..."
```

- `branch`：topology / spread / binpack / default（无注解退化）；
- `score`：仅 topology 分支有意义——单实例=被选实例与其他候选总分
  （**越低越好**），多实例=组合两两总分（**越高越好**，同卡对=300）；
  `-1`=注解缺失/损坏降级；其余分支恒 0。

**Node Event 告警**（`kubectl describe node` 或 `kubectl get events
--field-selector involvedObject.kind=Node`）：

| Reason | 级别 | 含义 |
|---|---|---|
| `PPUMigLayoutMissing` | Warning | MIG 资源存在但布局注解缺失/损坏，卡亲和退化为 first-fit（10 分钟去重） |
| `PPULayoutUpdated` | Normal | annotator 检测到布局变化并成功写入 |
| `PPULayoutCollectFailed` | Warning | ppu-smi 采集失败，注解保留旧值 |
| `PPULayoutPatchFailed` | Warning | 节点注解写入失败 |

事件同 reason 进程内 10 分钟节流：**连续两次布局变化（如演练
drain→disable 中 19→18 devices）只发首条事件**，第二次仅打
annotator 日志（plugin Pod 日志
`kubectl -n kube-system logs -l app.kubernetes.io/component=hami-ppu-device-plugin`
每次更新都有 `layout annotation updated` 行；旧版 systemd 节点
`journalctl -u ppu-mig-device-plugin`）。事件是提醒不是审计流水。

出现 `PPUMigLayoutMissing` 时按序排查：plugin DS Pod 状态
（`kubectl -n kube-system get pods -l app.kubernetes.io/component=hami-ppu-device-plugin`）
→ `kubectl get node -o yaml` 注解 → `ppu-smi -L`。

### C.8 升级回滚（hostPath subPath 部署，810E 实测）

**部署前先备份**（每次替换二进制前执行，md5 记录在案）：

```bash
cp -f /root/hami/bin/scheduler /root/ppu-test/scheduler.bak-$(date +%m%d-%H%M)
md5sum /root/ppu-test/scheduler.bak-*
```

**回滚调度器**（inode 替换 + 滚动重启，与部署同法）：

```bash
rm -f /root/hami/bin/scheduler
cp /root/ppu-test/scheduler.bak-<备份文件名> /root/hami/bin/scheduler
kubectl -n kube-system rollout restart deployment/hami-scheduler
kubectl -n kube-system rollout status deployment/hami-scheduler --timeout=180s
```

**回滚插件**（Pod/DS 模式：回退镜像后滚动重启；旧版二进制备份不再适用）：

```bash
# 在节点导入旧镜像 tar 并 retag 为 hami-ppu-device-plugin:v2.11.0-ppu.<old>
ctr -n k8s.io images import <old-plugin-image>.tar
# 改 examples/ppu/ppu-device-plugin-ds.yaml 的 image tag 后 apply
kubectl apply -f examples/ppu/ppu-device-plugin-ds.yaml
kubectl -n kube-system rollout status ds/ppu-mig-device-plugin-ds --timeout=180s
kubectl -n kube-system logs -l app.kubernetes.io/component=hami-ppu-device-plugin --tail=20
# 确认 serving 行（旧版 systemd 节点才用 stop/cp binary/start + journalctl）
```

**回滚后自检**：`Fit dispatch`/`Fit picked` 日志正常出（C.7）、
`kubectl get node` 的 PPU allocatable 与 `ppu-smi -L` 一致（附录 A
verify 三方核对）、无 `PPUMigLayoutMissing` 事件。

**注**：布局注解（`alibabacloud.com/ppu-mig-layout`）由插件维护，
随插件回滚自动回到旧版本行为；注解本身向后兼容（version 字段），
旧调度器忽略不识别的注解内容即可，无需清理。

### C.9 驱动 context 泄漏排障（2026-12-17 实锤，生产风险）

**症状**：某 MIG 实例或整卡上，新 Pod 容器内任何 CUDA 初始化
（`torch.cuda` import 后首次用卡）报：

```
[umd error]: HW under unreliable state, a RESET operation is needed! (lnx_device.cpp:1807:GetDeviceError)
torch.AcceleratorError: CUDA error: all HGGC-capable devices are busy or unavailable
Search for `hggcErrorDevicesUnavailable' ...
```

此前该设备上曾有进程 hang 后被强杀（`--force --grace-period=0`
删 Pod / `timeout` KILL / OOMKill 等）。

**根因**：进程异常终止后 CUDA context **驱动级残留**（实测
15 分钟以上不回收、跨容器持久）→ 该设备拒绝一切新 context。
**生产风险：单 Pod 崩溃放大为实例级故障**——后续调度到该实例的
Pod 全部启动失败（CrashLoop），直到实例重建。

**自愈（MIG 实例级，实测有效）**：

```bash
bash ppu-mig-ctl.sh drain <卡>              # cordon + 停 gpu_exporter + 等 fd 释放
bash ppu-mig-ctl.sh recreate-mig <卡> <gi>  # 原位重建泄漏实例（同卡邻居不动）
bash ppu-mig-ctl.sh verify                  # 三方核对 converge
bash ppu-mig-ctl.sh restore                 # uncordon + 起 exporter
```

实测：PPU0-GI0 / PPU1-GI0 泄漏后原位重建（新 uuid），35B Pod 随即
被 kubelet 调度到重建实例并完整服务（:8867 冒烟 200 OK）。

**整卡级（幽灵记录）**：死进程的 active compute 记录未被驱动清除
——`ppu-smi -r -i <卡>` 报 `active compute processes exist` 但
PID 表**为空**（幽灵记录；**非僵尸进程**——OS 进程表/设备 fd 全
干净，残留仅在驱动数据结构 + 硬件状态，实测 PPU4 假 `PPU-Util
100%`、功耗 167W/400W、显存 1MiB）→ reset 被挡，**仅整机重启可清**。
**实测治愈（2026-12-17）**：整机重启后 PPU4 完全恢复，正常承载
80B AWQ（VLLM::EngineCore 88696MiB，推理正常）。
当前 ppu-smi 无 busy/健康标志可读（umd error 仅 open 设备时打印），
自动探测依赖厂商暴露状态（问题报告 v1.4 已提需求）；当前以本节
手动排障 + 监控 Pod CrashLoop 间接发现。

**预防**：对 PPU Pod 优先优雅退出（`kubectl delete pod` 默认
grace），避免 `--force --grace-period=0`（SIGKILL 后 context
必残留）；推理引擎 hang 排障场景预期到泄漏，事后来一轮
recreate-mig。

### C.10 整机重启恢复 SOP（810E 实测 2026-12-17）

> **关键行为：PPU MIG 切分不跨重启持久**——重启后 MIG 模式与
> 实例全部丢失（`ppu-smi -L` 无 MIG 行、`ppu-smi mig -lgip`
> 报 `No MIG-enabled devices found`）。**根因（2026-12-24
> 修正）：非纯驱动易失**——`alixpu-mig-manager.service`
> （厂商/云管，oneshot，`WantedBy=multi-user.target +
> alixpu-gpu-reset.target`，**enabled 开机必跑**）执行
> `gpu-agent apply -t alixpu -c PPU-ZW810E`，按
> `/etc/alixpu-mig-manager/config.yaml` 的 custom-config
> （实测双节点均全 16 卡 `mig-enabled: false` + `mig-devices:`
> 空）**主动清掉 MIG mode 与实例**。含义：① 改该 config.yaml
> （或云管平台下发）可将 MIG 布局持久化（重启自动恢复，同
> NVIDIA mig-parted 模式）；② 当前全整卡配置对跨机 TP/PP 节点
> 是**保护机制**（A.6.1 堵点三：重启自动回整卡，不残留 MIG
> 断 ring）——**跨机节点勿改此配置**。同时 Profile ID 跨重启
> 漂移（实测重启前 4g48gb=5，重启后=9），**切分命令用短名语法
> 勿用 Profile ID**。以下为实测验证的完整恢复序列。

**① 停 gpu_exporter（必须先做）**

pg-exporter 持有全部 PPU 设备 fd，挡 `-mig 1`（内核日志实锤：
`[alixpu] PPU0000 contains 2 active process, please try reset
later ... Process[pg-exporter]`；用户态报错为误导性的
`MIG resources are in use`）：

```bash
systemctl stop gpu_exporter
```

**② 重建 MIG（enable 时驱动自动应用默认布局，实测 2026-12-21）**

```bash
ppu-smi -i 0 -mig 1 && ppu-smi -i 1 -mig 1   # enable + 自动布局
sleep 3
ppu-smi mig -lgi -i 0                         # 核对：2x 4g48gb (GI0/GI4)
```

810E 的 `-mig 1` enable 时驱动**自动应用 2×4g48gb 默认布局**（GI0=0:4、
GI4=4:4），一般无需 `-cgi` 手动创建（布局已存在时 `-cgi` 报 `Can't find
target GPU instance profile match parameter`）。仅非默认布局才需 `-cgi`。
Profile ID 本轮实测未漂移（=5，与重启前一致），但**切分命令仍用短名
勿用 Profile ID**（漂移发生过：另一轮重启后=5→9）。
注意 `ppu-smi` 主视图末列 `Default` 与 MIG 状态无关，判断 MIG 一律用
`ppu-smi mig -lgi`。

**③ 重启 device plugin（必须，2026-12-21 实测新增步骤）**

plugin 由 K8s（DS 模式）随机自启，**早于 MIG 重建**——启动时只注册整卡资源
`alibabacloud.com/ppu`（16 devices）。**新镜像已支持动态增发 MIG 资源**
（2026-12-25 实测：MIG 重建后约 1 个枚举周期 ~30s 自动注册
`alibabacloud.com/ppu-28u.4g48gb`）；若超过 60s 未收敛（旧镜像/旧版
systemd 单元不会动态注册），补一次滚动重启。否则 MIG Pod 经 HAMi
调度成功但 kubelet 侧无设备可分配，容器内 sglang/vllm 报 `No accelerator
/ Failed to infer device type`（第一代 Pod 实测失败路径）：

```bash
# 等待 1 个枚举周期后先核对；未收敛再强制刷新 DS
kubectl -n kube-system logs -l app.kubernetes.io/component=hami-ppu-device-plugin \
  --tail=50 | grep serving
kubectl -n kube-system rollout restart ds/ppu-mig-device-plugin-ds
kubectl -n kube-system rollout status ds/ppu-mig-device-plugin-ds --timeout=120s
# 旧版 systemd 节点：systemctl restart ppu-mig-device-plugin
# 预期：serving alibabacloud.com/ppu-28u.4g48gb (4 devices)
#        serving alibabacloud.com/ppu (14 devices)
kubectl get node <node> -o jsonpath='{.status.allocatable}'
# 预期 ppu=14 + ppu-28u.4g48gb=4
```

**④ recreate 全部 PPU Pod（`UnexpectedAdmissionError` 是终态）**

重启后 MIG 实例 UUID 全新、kubelet checkpoint 分配记录失效 →
原 Pod 卡 `UnexpectedAdmissionError` **不会自愈**，必须删除重建：

```bash
kubectl delete pod <pod> --grace-period=5
kubectl apply -f <pod.yaml>
```

**Pod 状态陷阱**：重启完成后 Pod 可能先显示 Running（kubelet
陈旧状态），分钟级后才翻转为 `UnexpectedAdmissionError`——
以服务冒烟为准，勿信 kubectl 状态。

**⑤ 恢复监控 + 冒烟验证**

```bash
systemctl start gpu_exporter
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:<port>/v1/models
```

**实测恢复时序**（2026-12-17，16 卡机器）：重启 ~8 分钟（POST +
驱动加载）→ MIG 重建 ~1 分钟 → 35B（35.73GiB 权重）就绪
~10 分钟 → 80B（46GiB 权重）就绪 ~12 分钟。全程 35B/80B 服务
中断约 50 分钟（含排障时间；纯执行约 25 分钟）。

**实测恢复时序**（2026-12-21 第二轮，SOP 修正版）：12:58 reboot →
15:16 MIG enable 自动布局（~1 分钟）→ 15:30 restart plugin →
15:39 35B ready（:8868，P0-GI4）→ 15:44 80B ready（:8000，P15）。
纯执行 **~30 分钟**（其中排障 25 分钟为第一代 Pod 未注入教训；
按本 SOP 顺序执行可 <15 分钟）。

**排障铁律（2026-12-21 新增，防误判）**

1. **kubelet 的 device plugin 注入发生在 CRI 层**——`kubectl get
   pod -o json` **永远看不到**注入的 env/mounts（pod spec 是裸的）。
   验证注入必须 exec 进容器：`kubectl exec <pod> -- env | grep
   VISIBLE`（预期 `CUDA_VISIBLE_DEVICES=MIG-<uuid>` +
   `PPU_MIG_VISIBLE_DEVICES=<ppu>:<gi>:<ci>`）。
2. **kubelet checkpoint 的正确读法**：
   `/var/lib/kubelet/device-plugins/kubelet_internal_checkpoint` 中
   `PodDeviceEntries[].DeviceIDs` 是 `{"-1": ["ppu0-gi4-ci0"]}` 结构
   （dict），`AllocResp`（base64）存 plugin 的完整注入响应——分配
   是否发生看这里，别看 pod spec。
3. **HAMi extender 的 bind 只写 annotation**（`bind-phase:
   allocating→allocated`），不做 spec 注入；annotation 卡在
   allocating 且容器在跑，多为 kubelet 侧设备分配链问题（如 ③
   的 plugin 未注册 MIG 资源）。

### C.11 PCCL 死锁进程强杀与实例不可用排障（2026-12-17 实锤）

**症状**：MIG 排障中 PCCL 探测进程死锁（见 A.6.1 堵点二），
`pkill -9` 强杀后，该 MIG 实例上所有新进程报：

```
torch.AcceleratorError: CUDA error: all HGGC-capable devices are
  busy or unavailable (hggcErrorDevicesUnavailable)
[umd error]: HW under unreliable state, a RESET operation is
  needed! (lnx_device.cpp:1807:GetDeviceError)
```

**根因**：强杀（SIGKILL）跳过驱动清理路径 → 实例 context 残留 +
硬件状态机进入 unreliable——与 C.9 同源的驱动级残留，但波及硬件
状态。**卡级 `ppu-smi -r` 也会被挡**（报
`active compute processes exist` 但 `ppu-smi -q` 的 Processes
表显示 None——内部计数与可见进程不一致，reset 死循环）。

**处理**：
1. **删 Pod 重试调度到干净实例**（临时，实测 3 次挂到脏实例后
   第 4 次调度到干净实例成功）；
2. **根治**：实例级重建（A.3 `recreate-mig`，删实例时驱动强制
   清 context）或整机重启（C.10）；
3. **预防**：PCCL 死锁进程**禁 pkill -9**——用容器级
   `nerdctl stop`（SIGTERM 优雅退出）或 `kubectl delete pod`。

### C.12 nerdctl 容器清理误伤 k8s 业务容器（高危，2026-12-17 实锤）

**症状**：清理手工容器时按镜像名匹配（如
`nerdctl ps -a | grep asllm | xargs nerdctl rm -f`），**把 k8s
业务 Pod 的容器一并强杀**（nerdctl ps 会列出全部 containerd
容器，含 k8s 容器；35B/80B 与排障手工容器用同款 asllm 镜像）。
受害 Pod `exitCode 137`，且 `restartPolicy: Never` 的 Pod 不会
自动重启（Error 终态，必须 delete + re-apply）。

**铁律**：nerdctl 清理必须排除 k8s 容器：

```bash
# 正确：只清手工容器（k8s 容器 NAME 带 k8s:// 前缀）
nerdctl ps -a | grep <目标镜像> | grep -v 'k8s://' | awk '{print $1}' | xargs -r nerdctl rm -f
```

**附带**：`restartPolicy` 记得按业务定——生产常驻服务用
`Always`（误杀后 kubelet 自动拉起，本轮 35B/80B 若是 Always 则
只需等恢复）；`Never` 适合排障/一次性任务。

### C.13 官方 ack-ppu-exporter 810E 部署实录与指标对比（2026-12-21 实测）

官方镜像 `registry-cn-wulanchabu.ack.aliyuncs.com/acs/gpu-prometheus-exporter-ppu:ppu-v4.5.3-*`
（匿名可拉）。文档仅标 M890P，**810E 实测可跑**，但需跨过三坑：

**坑 1：SONAME 不匹配（致命）**。厂商 dcgm-shim 文件名为
`libdcgm.so.4`（/opt/dcgm-shim/），但内部 `SONAME=libdcgm.so.3`。
exporter 启动时按 SONAME 查 ldconfig cache（二进制 strings 实锤
检查逻辑），cache 里永远只有 `libdcgm.so.3` 条目 → 启动即报
`the libdcgm.so.4 library was not found`。**修复**：两字符串等长，
sed 二进制替换 patch 副本（不动厂商原件）：

```bash
cp /opt/dcgm-shim/libdcgm.so.4 /root/ppu-test/libdcgm-patched.so.4
sed -i 's/libdcgm\.so\.3/libdcgm.so.4/g' /root/ppu-test/libdcgm-patched.so.4
readelf -d /root/ppu-test/libdcgm-patched.so.4 | grep -i soname  # 验证
```

**坑 2：SDK 路径**。entrypoint 硬编码 `source
/opt/PPU_SDK/envsetup.sh`，810E 的 SDK 在 `/opt/pg1` → 挂载对齐
`-v /opt/pg1:/opt/PPU_SDK:ro`。

**坑 3：库收录方式**。容器是 Ubuntu 24.04（库路径
`/usr/lib/x86_64-linux-gnu`，非 /usr/lib64）；单文件 bind mount
和跨路径 symlink 均**不生效**（ldconfig 不收），必须**复制真实
文件 + ldconfig**。探测容器（自定义 entrypoint）：

```bash
nerdctl run -d --name ppu-official-probe --privileged --network host \
  -v /opt/pg1:/opt/PPU_SDK:ro \
  -v /root/ppu-test/libdcgm-patched.so.4:/opt/libdcgm-patched.so.4:ro \
  --entrypoint bash $IMG -c '
    cp /opt/libdcgm-patched.so.4 /usr/lib/x86_64-linux-gnu/libdcgm.so.4
    ldconfig
    exec /usr/local/dcgm/ppu-amperf-exporter-entrypoint.sh'
# 起来后 :9400/metrics
```

**指标对比**（16 卡实测：官方 533 行/31 族 vs 自研 123 行/10 族）：

| 维度 | 官方 | 自研（A.5） |
| --- | --- | --- |
| 利用率 | PPU/MEM/DEC/ENC | PPU |
| 显存 | TOTAL/USED/FREE/ALLOCATED | TOTAL/USED |
| 温度 | PPU + Memory | PPU |
| 功耗 | ✓ | ✓ |
| 时钟 | SM + MEM | ✗ |
| PCIe | Link Width | ✗ |
| NVLINK/ECC/XID | 带宽/行重映射/XID | ✗ |
| **MIG 实例维度** | **✗（完全没有）** | **✓（instance_count/info）** |
| 容器分配维度 | ✓（ecs/k8s pod 映射） | ✗ |
| 部署成本 | 三坑（SONAME patch 等） | 单 python 文件 |

数值有效性：810E 上 shim 翻译正确（modelName/UUID/驱动版本与
ppu-smi 一致，温度/功耗合理）；空载卡 util=0/fb=0 符合预期。

**自研 exporter 单套路线结论（已落地 2026-12-21）**：A.5 v2
扩展实测通过（605 行/33 族，见 §A.5）——覆盖官方 31 族中 ~28
族（NVLINK 带宽 810E 无此硬件、XID 暴露面由 throttle/ECC 替代、
ENC/DEC util 驱动未暴露），额外提供官方没有的 PCIe Tx/Rx 吞吐、
DRAM ECC 四元组、Retired Pages、Throttle Reasons 全表、
Power Limit、**MIG 实例维度**；容器分配维度经
`ppu_device_allocated{device,resource,pod,namespace}` 补齐
（pod annotation 同源）。**生产用自研单套（:9402），官方
probe（:9400）仅留对照**；官方三坑（SONAME patch 等）不再
是生产路径的必修课。


