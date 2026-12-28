# PPU 新增节点纳管手册（kubeadm 横向扩容 runbook）

> **适用**：单 master（kubeadm）集群新增 PPU 节点（如 810E +
> node2）。与 DEPLOY.md 的关系：DEPLOY.md 覆盖首节点（810E）全
> 流程，本文只写**增量**——节点预检/join/节点级组件/资产/多机
> 验收；组件部署细节引用 DEPLOY.md 对应章节。内网镜像仓库 tag/digest
> 与部署映射见 [REGISTRY.md](REGISTRY.md)。
>
> **基线参照**：810E 实测 2026-12-16；假设新节点同批次交付
> （驱动预装、数据盘预组）。不同批次按 A 节预检表逐项对齐。

## A. 节点预检（加入集群前，约 10 分钟）

> 速查表如下；**任一项不符的排查与恢复步骤见 A.1 逐项指引**。

| # | 检查项 | 命令 | 810E 基线 | 不符的后果/处置 |
| --- | --- | --- | --- | --- |
| 1 | PPU 设备节点 | `ls /dev/alixpu*` | alixpu/ctl/sep/ppu0-15 | 缺→驱动未装，先装厂商驱动 |
| 2 | 设备 major | `stat -c '%t:%T' /dev/alixpu /dev/alixpu_sep` | 235:0 系/510:0/511:0/507:0 | 变了→cgroup 放行 majors 对应改（方式二 `--cgroup-allow-majors`/方式一脚本 MAJORS） |
| 3 | 驱动/SDK | `ppu-smi -q -i 0`（header） | 2.1.1-rbd / SDK 2.2.0 / CUDA 13.0 | 跨机 pp 需两节点严格一致 |
| 4 | ppu-smi | `ppu-smi --version` | 1.22 / 1.31（复测兼容） | exporter/脚本依赖此数据面 |
| 5 | cgroup 版本 | `stat -fc %T /sys/fs/cgroup` | tmpfs（**v1 hybrid**） | cgroup2fs→v2，无需 cgroup-allow |
| 6 | containerd | `containerd --version` | 1.6.32 | ≥2.0 走 CDI，另行适配 |
| 7 | kubelet | `kubelet --version` | 与 master 一致 | 版本差过大 join 失败 |
| 8 | 数据盘 | `df -h /bmcp` | 14T xfs（LVM bmcp_vg-bmcp_lv） | 缺→按厂商文档组 LVM/挂载 |
| 9 | 网卡 | `ip -4 -o addr show` | 8 网卡，业务网 **bond0** | 记录跨机通信网口（E.5 用） |
| 10 | /dev/shm | `df -h /dev/shm` | 754G | hostIPC 大模型部署依赖 |
| 11 | 内存 | `free -g` | 1507G，无 swap | 权重加载/编译需要 |

> 预检全绿再进 B。第 5 项决定 C 节设备放行形态（v1 节点必配：
> 方式二自研插件已内置 `--cgroup-allow`，方式一官方插件需补
> ppu-cgroup-allow 守护；v1 下不配则所有 PPU Pod `open` 恒
> EPERM，见 DEPLOY.md §A.6）。

### A.1 预检失败处置指引（逐项）

**#1 设备节点缺失**（`ls /dev/alixpu*` 部分或全部无输出）

```bash
lsmod | grep -i alixpu            # 驱动模块是否加载
ls /opt/pg1/                      # 驱动包目录是否完整（810E 基线）
cat /proc/devices | grep -iE 'alixpu|sep'   # 字符设备注册与 major
systemctl list-units | grep -i ppu          # 驱动相关服务状态
```

- 模块未加载：按厂商文档 `modprobe` 或起驱动服务；
- 模块在但节点缺：devtmpfs 异常，`udevadm trigger` 后复验；
- 均无效：驱动重装（**厂商支持**，对齐 2.1.1-rbd），重装后
  重跑本表 #1-#4。

**#2 设备 major 变化**（驱动版本不同导致动态 major 漂移）

```bash
cat /proc/devices | grep -iE 'alixpu|sep'   # 实际 major
```

- 改 cgroup 放行 majors（基线 235/507/510/511，对应
  alixpu 系/imex/sep/ctl）——方式二改插件启动参数
  `--cgroup-allow-majors` 后 restart；方式一改
  `ppu-cgroup-allow.sh` 的 MAJORS 后 `systemctl restart
  ppu-cgroup-allow`；
- 起临时 Pod 复验 open 不再 EPERM。

**#3 驱动/SDK 版本不一致**（跨机 pp 场景强约束）

- 单机场景：可容忍小版本差，**记录在案**（跨机前必须对齐）；
- 跨机场景：node2 升/降到 810E 同版本（2.1.1-rbd/SDK 2.2.0/
  CUDA 13.0），**先升 node2 再逐项复测本表**；
- 驱动升级会联动 #1/#2（major 可能漂移），升级后全表重跑。

**#4 ppu-smi 版本不符**

- exporter/ctl/planner 脚本依赖 v1.22 数据面（`mig` 子命令、
  `--query-ppu` CSV、`-L`）；v1.31 已于 2026-12-17 复测兼容
  （ctl drain/recreate-mig/verify/restore 全流程）；
- 处置：从 810E `/opt/pg1/ppu-smi` 拷贝或厂商包对齐版本，
  复验 `ppu-smi mig -lgi` 可用。

**#5 cgroup 版本判断**

- `tmpfs`（v1 hybrid，810E 基线）：走 C 节默认路径（设备放行
  必配——方式二插件已内置 `--cgroup-allow`，方式一需脚本）；
- `cgroup2fs`（v2）：**跳过 cgroup 放行**，改验 BPF 设备过滤
  ——起临时 Pod 实测 open；不通则检查 devices BPF 程序放行规则
  （本文未覆盖，另行适配）；
- 混合挂载：确认 `devices` 控制器归属
  （`grep devices /proc/self/cgroup`），按所属版本走对应路径。

**#6 containerd 版本**

- 1.6.x（基线 1.6.32）：无 CDI，走 cgroup-allow 方案；
- ≥2.0：有 CDI，可改 `/etc/cdi/` 设备清单方案（本文未覆盖）；
  为对齐基线建议保持 1.6.x；
- kubelet ↔ containerd CRI 版本不兼容：对齐 master 侧版本
  （见 #7）。

**#7 kubelet 版本不符**（join 前提）

```bash
# 对齐 master 版本（skew 策略：kubelet 不得高于 apiserver 两个小版本）
kubelet --version                                # node2
kubectl version --output=yaml | grep gitVersion  # master
```

- 处置：`mirrors.aliyun.com/kubernetes-yum` 装同版本
  kubelet/kubeadm/kubectl；已装错用 `yum downgrade`；
- 建议同时 `yum-plugin-versionlock` 锁版本，防 yum upgrade 漂移。

**#8 数据盘缺失**（`df -h /bmcp` 无输出）

```bash
lsblk                            # 4×3.5TB nvme 是否在位
pvs && vgs && lvs                # LVM 是否已组（bmcp_vg-bmcp_lv）
```

- 已组未挂载：`mount /dev/mapper/bmcp_vg-bmcp_lv /bmcp` 并写
  /etc/fstab（`defaults,noatime`）；
- 未组 LVM：按厂商交付文档 `pvcreate/vgcreate/lvcreate -l
  100%FREE` + `mkfs.xfs`；
- 无数据盘：D 节资产改放系统盘（容量评估 39.4+49.3GB）或
  NFS；`/bmcp/models` 路径与 Pod 清单的 hostPath 一致即可。

**#9 网卡拓扑差异**

- 确认 node2 ↔ master 互通网口（`ping <master-bond0-ip>`），
  记录 bond 名；
- 无 bond0（命名不同）：E.5 的 `NCCL_SOCKET_IFNAME` 按实际
  网口名替换；
- 跨机防火墙：放行 10250（kubelet）/6443（apiserver）/模型
  服务端口（如 8866）。

**#10 /dev/shm 不足**（大模型场景建议 ≥500G）

```bash
# tmpfs 默认为内存 50%；不足时 fstab 调整后 remount
grep /dev/shm /etc/fstab
mount -o remount,size=754G /dev/shm
```

**#11 swap 未关 / 内存不足**

```bash
swapoff -a && sed -i.bak '/swap/s/^/#/' /etc/fstab   # kubelet 要求
free -g                                                # 复验 swap 全 0
```

- 内存不足 1507G 基线：评估权重加载（46GB）+ 编译并发 + page
  cache 峰值后再纳管；多副本场景按副本数放大。

## B. 加入集群（kubeadm join）

```bash
# 1) master（810E）上生成 join 命令（token 默认 24h 有效）
kubeadm token create --print-join-command

# 2) 新节点执行输出的命令（containerd socket 为默认时无需
#    --cri-socket；曾有自定义则加 --cri-socket /run/containerd/...）
kubeadm join <master-ip>:6443 --token <token> \
    --discovery-token-ca-cert-hash sha256:<hash>

# 3) master 上验证
kubectl get nodes                       # 新节点 Ready（CNI 是 DS 自动覆盖）
kubectl get pods -n kube-system -o wide | grep <node2>   # CNI/kube-proxy 就位
```

集群级组件**自动覆盖新节点，无需重装/重启**：

| 组件 | 形态 | 新节点表现 |
| --- | --- | --- |
| hami-scheduler/webhook | Deployment（kube-system） | 全集群生效 |
| CNI/kube-proxy | DaemonSet | 自动调度到新节点 |
| ppu-mig-manager（DS 化） | DaemonSet | 按 nodeSelector 覆盖（C 节打标签） |

## C. PPU 设备链部署（节点级三件套）

组件从离线包 `ppu-node-components-v2.11.0-ppu.2.tgz`（Pod 形态：
plugin 镜像 + DS manifests + 宿主脚本 + `install.sh`）安装，
或从 810E `/root/ppu-test/` 拷贝。**v2.11.0-ppu.2 起三件套全部
DS Pod 运行，不再使用 systemd 二进制安装**（迁移 SOP 见
charts/hami/OFFLINE-INSTALL.md"从旧版 systemd 形态迁移"节）。

**C.0 受限 kubeconfig（worker 节点必做，先于插件启动）**：

> worker 节点 join 后**没有** `/etc/kubernetes/admin.conf`（kubeadm
> 只在 control-plane 生成），而自研 plugin 的 annotator（layout 布局
> 注解）与 exporter v2 分配层都要访问 API。**不要复制 admin.conf 到
> 业务节点**（= cluster-admin 凭据落地）。用受限 SA：

```bash
# control-plane 上执行（RBAC：nodes get/list/patch + pods get/list
# + events create，最小集）：
kubectl apply -f systemd/ppu-node-rbac.yaml
# 等 TokenRequest 填充（1-2s），组装节点侧 kubeconfig：
CA=$(kubectl get secret ppu-node-annotator-token -n kube-system \
     -o jsonpath='{.data.ca\.crt}')
TOKEN=$(kubectl get secret ppu-node-annotator-token -n kube-system \
     -o jsonpath='{.data.token}' | base64 -d)
# 注意：kubeconfig 的 token 字段填 JWT 明文（须 base64 -d），
#       certificate-authority-data 才是直接填 base64——两个
#       字段编码规则不同（2026-12-22 实测坑）
cat > ppu-node.conf <<EOF
apiVersion: v1
kind: Config
clusters:
- name: ppu-cluster
  cluster:
    server: https://<master-ip>:6443
    certificate-authority-data: ${CA}
users:
- name: ppu-node-annotator
  user:
    token: ${TOKEN}
contexts:
- name: ppu-node-annotator@ppu-cluster
  context: {cluster: ppu-cluster, user: ppu-node-annotator}
current-context: ppu-node-annotator@ppu-cluster
EOF
# 传到新节点并限权
install -m 600 ppu-node.conf /etc/kubernetes/ppu-node.conf
```

**部署步骤（Pod/DS 模式，主路径）**：对接
`ppu-node-components-v2.11.0-ppu.2.tgz` 一键安装（解包后跑包内
`install.sh`），或手工执行以下四步：

```bash
# 1) 导入新组件镜像（包内 images/ 或 810E dist/ 的 tar）
ctr -n k8s.io images import hami-ppu-device-plugin-v2.11.0-ppu.2.tar
ctr -n k8s.io images ls | grep 'hami-ppu-device-plugin:v2.11.0-ppu.2'
# 本地导出 tar sha256: dfc623dd…a186b4（334,817,792 字节）

# 2) 放宿主脚本（plugin 在镜像内；exporter/manager 由 DS nsenter
#    宿主 python3 运行，脚本不在镜像里，新节点必须落盘）
install -d /root/ppu-test
install -m 755 scripts/ppu-smi-exporter.py scripts/ppu-mig-manager.py \
               scripts/ppu-mig-planner.py scripts/ppu-mig-ctl.sh \
               /root/ppu-test/
ln -sf /root/ppu-test/ppu-mig-ctl.sh /usr/local/bin/ppu-mig-ctl.sh
#    前置：C.0 的 /etc/kubernetes/ppu-node.conf 已就位；manager DS
#    另需本地镜像 docker.io/library/hami:v2.11.0-ppu.2（或 ppu-test）

# 3) apply plugin / exporter DS（含 SA / RBAC / ConfigMap，见 manifests/）
kubectl apply -f manifests/ppu-mig-device-plugin-ds.yaml
kubectl apply -f manifests/ppu-smi-exporter-ds.yaml
#    manager DS 由 scripts/ppu-mig-ds-deploy.sh（DEPLOY §A.4）部署

# 4) 等待滚动完成
kubectl -n kube-system rollout status ds/ppu-mig-device-plugin-ds --timeout=120s
kubectl -n kube-system rollout status ds/ppu-smi-exporter-ds --timeout=120s
```

> 旧版 systemd 二进制安装（`install -m 755 ppu-mig-device-plugin` +
> unit enable）自 v2.11.0-ppu.2 起废弃，仅存量节点迁移参考
> （`charts/hami/OFFLINE-INSTALL.md` 迁移节）。存量节点先
> `systemctl disable --now ppu-mig-device-plugin ppu-smi-exporter`，
> 禁止与新 Pod 形态双跑。

**manager 防双跑**（DS 化后由 DS 覆盖；本机若有 systemd 版先禁用）：

```bash
systemctl disable --now ppu-mig-manager 2>/dev/null || true
# 打节点标签（DS nodeSelector + ConfigMap 档位入口）
kubectl label node <node2> alibabacloud.com/ppu-mig-config-profile=baseline
```

**可观测性 label（强烈建议随节点加入时打）**：整卡显存记账读
`aliyun.accelerator/ppu_mem`（阿里云 ECS 自动打，自建物理机没有；
缺失仅影响整卡 `hami_*_memory_*` 指标，不影响调度与 MIG）：

```bash
# PPU-ZW810E（96GB HBM）：
kubectl label node <node2> aliyun.accelerator/ppu_mem=98304MiB --overwrite
# 忘打后补的生效方式见 DEPLOY.md §A.7 坑 2（须触发 plugin 重注册：
# kubectl -n kube-system rollout restart ds/ppu-mig-device-plugin-ds；
# 且补打前已调度的整卡 pod 需重新调度才携带显存份额）
```

**验证**：

```bash
kubectl -n kube-system get ds,pods -o wide | grep -E 'ppu-mig-device-plugin|ppu-smi-exporter'
kubectl -n kube-system logs -l app.kubernetes.io/component=hami-ppu-device-plugin --tail=20 \
  | grep serving                                  # 上报日志
kubectl describe node <node2> | grep -A4 Allocatable
# 期望含：alibabacloud.com/ppu 与 ppu-28u.4g48gb（与节点 MIG 布局一致）
curl -s http://<node2-ip>:9402/metrics | grep ppu_up      # exporter（可选）
# v2 验证（33 族）：grep -c '^# HELP' 期望 33；
# grep ppu_device_allocated 期望已有 pod 的设备映射行
# 分配视图（scheduler :9395，见 DEPLOY.md §A.7）：
# hami_gpu_memory_limit_bytes{device_type="ppu"} 期望 98304MiB 换算字节数（label 已打）
```

### C.14 三件套容器化：systemd → DS Pod（Phase 1，双节点实测 2026-12-23）

解决多节点分发/升级难（此前二进制+systemd 逐台 scp+restart）。三件套全部
DS 化：plugin/exporter/manager 均为 `kube-system` 下 DS，升级=
`kubectl rollout restart ds`（秒级滚动，已跑 pod 无损——kubelet checkpoint
保留设备注入，tp2pp2 双 pod 107 分钟运行实测无中断）。

**镜像**：内网仓库 `registry.pubdev.cloud/ai-platform/hami-ppu-device-plugin:v2.11.0-ppu.2`
（与本地名 `hami-ppu-device-plugin:v2.11.0-ppu.2` 同 digest，完整 tag/digest
与拉取/部署映射见 [REGISTRY.md](REGISTRY.md)；源码 `cmd/hami-ppu-device-plugin`
构建+`ppu-smi` 打包；base=hami 镜像 ubuntu 层；buildkit Dockerfile 正规构建，
镜像 sha256 `728ced80…394a7b`；本地导出 tar
`dist/hami-ppu-device-plugin-v2.11.0-ppu.2.tar`，334,817,792 字节，sha256
`dfc623dd…a186b4`；旧名 `ppu-mig-device-plugin` 仅保留 DS 名
`ppu-mig-device-plugin-ds` 与历史 systemd unit 文件。注意 kube-scheduler 等
distroless base 无 glibc，动态二进制报 `exec: no such file or directory`）。

**切换 SOP**（约 1 分钟窗口，期间新 pod 不可调度该节点，已跑 pod 不受影响）：

```bash
# 1) 双节点停 systemd：systemctl stop ppu-mig-device-plugin ppu-smi-exporter
# 2) apply DS（examples/ppu/ppu-device-plugin-ds.yaml、ppu-smi-exporter-ds.yaml）
# 3) 验证：plugin 日志 "serving alibabacloud.com/ppu (16 devices)"
#    + layout annotation updated；exporter :9402 ppu_up 1
# 4) 双节点 disable systemd（防重启回 systemd）
```

**plugin DS 要点**（实测坑）：
- `--ppu-smi=` 必须显式指（默认 /usr/bin 找不到，镜像内 /usr/local/bin）；
- kubeconfig hostPath File 挂载：mountPath 写**完整文件路径**（挂目录名报
  `not a directory`）；810E 需先从 node2 补 `/etc/kubernetes/ppu-node.conf`；
- `--node-name=$(NODE_NAME)`+fieldRef spec.nodeName（替代 systemd 硬编码）；
- 挂载：kubelet device-plugins sock+ppu-node.conf+alixpu-caps/imex/sep+
  /sys/fs/cgroup（--cgroup-allow 扫描 v1 devices）；
- **MIG 识别依赖 PPU SDK lib**（2026-12-25 实测）：容器内 ppu-smi 解析 MIG
  profile 时 dlopen `libhgml.so`/`libalippu.so`（沿 LD_LIBRARY_PATH 搜索），
  独立镜像（hami base ubuntu 层）无 SDK lib → MIG 行输出 `Not Found`（与
  ppu-smi 版本无关：v1.28 与 sdk 版同样现象）；DS 挂宿主
  `/opt/pg1/targets/x86_64-linux/lib` → `/opt/ppu-sdk/lib` +
  `LD_LIBRARY_PATH=/opt/ppu-sdk/lib` 后正常输出 `MIG 28u.4g48gb`（驱动标准
  安装路径，零镜像体积成本）。asllm 镜像自带 `/usr/local/PPU_SDK`（lib 3.0G）
  无需挂，vllm/sglang pod 无 lib hostPath。

**manager Pod 模式兼容（2026-12-28）**：`verify` 已等齐 annotation /
allocatable / ppu-smi 三方收敛后，`apply_changes` 仅在旧 systemd 单元
仍 active 时 `systemctl restart ppu-mig-device-plugin` 兜底；Pod/DS 模式
直接依赖新 plugin 枚举周期自动注册 MIG 资源，不再调用已退役的
systemctl（否则每次切分都会误记 `state=error`）。升级宿主脚本后需
`kubectl -n kube-system rollout restart ds/ppu-mig-manager` 使新逻辑生效。

**exporter DS 要点**：nsenter 式（hostPID+privileged，nsenter -t 1 宿主
python3 跑 /root/ppu-test/ppu-smi-exporter.py）——脚本不在镜像里，**新节点
须先放脚本**（node2 缺脚本 CrashLoop 实测，rsync 补上自愈）。manager 同理
（node2 缺镜像 ImagePullBackOff 6h 实测，save+rsync+ctr import 后自愈——
**无 registry 环境新节点接入必须带镜像+脚本，见 G 速查**）。

**升级链路 demo**（2026-12-23 实测）：`kubectl rollout restart ds
ppu-mig-device-plugin-ds` → 双 pod ~10s 滚动完成 → 调度冒烟
（ppu:1 pause pod bind+Running）✓ → tp2pp2 服务 0 中断 ✓。

**线上 MIG 端到端实测（2026-12-25）**：临时把卡 0 切为
`4g48gb,4g48gb`（2×`MIG 28u.4g48gb`）→ 部署后的 DS 约 30s 注册
`alibabacloud.com/ppu-28u.4g48gb`（2 devices），allocatable 变为
`ppu:15 + ppu-28u.4g48gb:2`，插件日志
`serving alibabacloud.com/ppu-28u.4g48gb ... (2 devices)`，annotator
刷新为 17 devices/120 pairs（`ppu0-gi0-ci0`/`ppu0-gi4-ci0`），无
`Not Found` 回退；清理 CI/GI 并禁用 MIG 后约 20s 回落 `ppu:16`、注解刷新回
整卡。切/禁 MIG 前须 `systemctl stop gpu_exporter`（`gpu_exporter.service`
持有全部卡 fd），完成后 `systemctl start gpu_exporter`。监控接入见
`DEPLOY.md §A.9`。

## D. 资产拉取（跑大模型才需要）

hosts/ossutil/凭证从 810E 拷贝（`/root/.ossutilconfig`，**权限
600，含 AK/SK 勿入库**），或按厂商文档配置：

```bash
# 内网 registry 镜像 tag/digest 与部署映射见 REGISTRY.md（asllm-ppu 完整 tag）：
#   registry.pubdev.cloud/ai-platform/asllm-ppu:2.2.1-post.qwen4.devel-pytorch2.13.0-ubuntu24.04-sail2.2.0-cuda13.0-sglang0.5.22-vllm0.27.0-py312
# 离线导入方式：
# 镜像（39.4GB）+ 模型（49.27GB）内网约 2 分钟（~700MB/s）
ossutil cp oss://jefft/images/<asllm-tar> /bmcp/images/
ctr -n k8s.io images import /bmcp/images/<asllm-tar>
ctr -n k8s.io images tag <导入ID> docker.io/library/asllm:qwen4-devel
ossutil cp -r oss://jefft/modelsTest/Qwen3-Next-80B-A3B-Instruct-AWQ-4bit \
    /bmcp/models/
```

## E. 多机验收测试矩阵

| # | 测试 | 要点 | 通过标准 |
| --- | --- | --- | --- |
| 1 | 双节点调度分布 | 2 个 `ppu: 1` Pod 逐个创建 | 各绑一卡，describe 注解正确 |
| 2 | ScoreNode 行为观察 | 同构请求连续提交 | 收集打分/绑定日志（大节点语义数据） |
| 3 | 多副本 Deployment | qwen3next ×2 副本 | 副本分布两节点（hostNetwork 端口错开） |
| 4 | ConfigMap 档位切换 | node2 独立 label 切 training/baseline | 仅 node2 变更，810E 不受影响 |
| 5 | 跨机 pp（进阶） | 见下方注意事项 | 先 1-4 全绿再上 |

**定向测试铁律：nodeSelector，禁 nodeName**——HAMi webhook
`vgpu.hami.io` 硬拒带 `nodeName` 的 PPU Pod（`pod has node
assigned`，设计使然：nodeName 绕过 extender 打分）。

**E 节实测回填**（2026-12-22，node2=
`3028051601.cloud.j03.a3r301`，16 整卡裸机无 MIG）：

- **纳管**：kubeadm join 一次过，Ready 无 taint；CNI/kube-proxy
  DS 自动覆盖 ✓；C.0 受限 kubeconfig + C 节三件套部署后 plugin
  serving（16 devices）、annotator 写 layout（16 设备 120 拓扑对，
  纯整卡无 gi）✓；
- **E.1 变体（定向新节点）**：pause pod + `nodeSelector:
  kubernetes.io/hostname: <node2>` + `limits ppu: 1` → 6s Running
  在 node2；annotation `...,ppu,98304,100` ✓；scheduler 容器级
  metrics（`hami_vgpu_memory_allocated_bytes{node=<node2>}`=
  1.03e11）✓；exporter v2.1 隔离 ✓（node2 exporter 报本节点
  pod，810E 不报）；
- **E.2 多节点调度策略矩阵**（2026-12-22，`kubectl logs -c
  vgpu-scheduler-extender` score/Fit dispatch 日志实锤）：
  - 节点默认 binpack：810E default score 4.90（2/18 占用）>
    node2 0.00 → 选最高 → sched-a/b 连续落 810E ✓；
  - pod 覆盖 `hami.io/node-scheduler-policy: spread` → 选最低
    → sched-c 落 node2 ✓；
  - 卡默认 spread：ppu-6/ppu-7 错卡；MIG 双实例跨卡
    （`-3 + -0`，`Fit dispatch branch="spread" nums=2
    candidates=3`）✓；
  - 已切 MIG 卡从整卡候选剔除（810E 整卡 candidates=12 =
    16 − 2 MIG 卡 − 80B − sched-a）✓；
  - ScoreNode 碎片感知：单实例/跨卡 spread 恒 0；不实现
    PolicyNeutralScore，聚合分按 `fragmentationScoreScale`（1e-4）
    缩放，仅作节点占用分相同时的 tie-break，不覆盖节点
    binpack/spread 占用分；
  - **版本对齐注**：集群 hami-scheduler 镜像为 ppu-test
    （P2.5 build，调度逻辑与 v2.11.0-ppu.1 一致，记账修复
    d54f40f3 不影响调度决策）；升级正式镜像后建议重跑本矩阵；
  - **E.2 v2.11.0-ppu.2 回归**（2026-12-23，scheduler 升级
    `hami:v2.11.0-ppu.2`（00e346dd，含上游 #3882 MIG Filter
    缓存修复）后重跑，node2 定向 6 矩阵全绿）：
    - m1 ppu:1 binpack ✓（`branch="binpack"` picked ppu-13@15，
      candidates=12=14−tp2pp2 head 2，hasCardInfo=true）；
    - m2 ppu:1 spread ✓（picked ppu-7@9）；
    - m3 **ppu:2 binpack（新增）** ✓（nums=2，picked
      ppu-13@15+ppu-12@14——紧邻聚集）；
    - m4 **ppu:2 spread（新增）** ✓（picked ppu-7@9+ppu-1@3——
      分散，与 binpack 组合区分明确）；
    - m5 MIG ppu-28u.4g48gb:1 ✓（candidates=4 MIG 池，picked
      -3@1，Idx=17 CustomInfo.ppuCard=1）；
  - m6 节点策略（无 nodeSelector）✓（810E score 6.63 vs
    node2 3.47，低分优先选 node2，语义与设计一致）；
  - m7 **topology-aware（2026-12-24 补测，node1 定向）** ✓
    （TP4 worker 占 ppu-2/10 排除后 12 候选：ppu:2 落 ICN2
    双链路对 ppu-8+ppu-11@200 分——12 个并列最优之一，两两
    总分最高；ppu:1 单卡反向落边缘卡 ppu-9@209 分——与空闲
    候选总分最低，黄金枢纽 ppu-4/5/7@708 分避开留给多卡任务；
    `Fit picked` 决策分+hint 可解释（"single=lowest total,
    multi=highest pair sum, -1=annotation missing"）；node
    lock 竞争重试 3 轮每轮同选（决策确定性）；拓扑三档
    200×16/100×24/1×80 对差异显著；ICN2 vs SYS 卡对的 TP2
    性能量化待单机 P1-1 顺带实测）；
  - 全部 bind 成功+节点锁 set/release 正常+pod 删除后
    cache cleanup 即时；
- **已知差异（非阻塞）**：node2 无 `ppu-28u.4g48gb` 资源（未切
  MIG，布局选择）；exporter 31 族（applied 族需 manager DS，未
  部署不出现属正常）；`ppu-smi mig -lci` 每 10s 报 exit 6（无
  MIG 实例的预期路径，噪音不阻塞）；
- **E.3 多副本 Deployment**（2026-12-22，14 副本 ppu:1 pause
  pod 并发创建，完整等待版）：
  - **binpack 溢出语义 ✓**：最终 13 副本填满 810E 全部空闲
    整卡（allocatable 14 − 80B 占 1 = 13）+ 1 副本溢出 node2，
    无 Pending、无双占（每 pod 唯一设备 UUID）、无超卖；
  - **并发绑定串行化（生产行为预期）**：HAMi 节点锁（bind
    后锁 30s 防双占竞态）——14 副本并发创建时 28 次
    `BindingFailed: node lock contention`，全 Ready 412s
    ≈ N×30s 串行绑定；**批量扩容就绪时间按 N×30s 预估**，
    串行创建（逐个 apply/滚动）不受影响；
  - 释放回落 ✓（delete 后 scheduler 记账 0 残留）；
- **E.3b ppu:2 多卡并发矩阵**（2026-12-24，pause pod，P1-2）：
  - **6×ppu:2 并发 pin node1**：全 Ready @172s（≈6×30s
    串行锁，E.3 的 N×30s 预期在多卡同样成立）；node lock
    contention 102 次零失败；**12 卡互斥无双占**（逐 pod
    注解核对 0,1,3,4,7,8,9,11,12,13,14,15）；不挤占在跑
    TP4 worker（卡 2/10 保持）；
  - **第 7 个占满剩余**：拿到最后 2 张空闲卡 5/6（14 卡
    全满）；**第 8 个无 pin 溢出**：binpack 溢出 node2
    （node1 100% 满），拿 1/8 避开 TP4 head（2/3）；
  - **释放回落 ✓**：并发 delete 8 pod 残留 0、cache
    cleanup 即时（8 次）、释放卡立即可复用（重新 apply
    秒级拿回 3/8）；TP4 head/worker 全程无扰（92m）；
  - **卡对模式**：并发+卡默认 spread——每 pod 2 卡分散
    （无紧邻聚集；单 pod 的 binpack 卡策略才聚集，见
    E.2 m3）；并发锁重试基于最新 cache（无 stale 双占）；
  - **核对铁律**：占卡必须实时查注解——pod 重新 apply 后
    分配会变（TP4 head 从 1/7 变 2/3），引用历史快照会
    误判双占；
- **E.4 ConfigMap 档位切换**（2026-12-23，node2 双档全链实测）：
  - **部署链**：DS（nsenter 宿主跑 manager）+ ConfigMap
    `ppu-mig-config`（baseline='ppu=14,ppu-28u.4g48gb=4' /
    training='ppu=12,ppu-28u.4g48gb=8'）+ node label 触发；
    worker 节点前置：宿主 `/root/ppu-test/`（脚本+kubeconfig）+
    本地镜像（810E ctr export → scp 内网 → import，119MB
    0.4s）；
  - **baseline**：16 整卡 → 14+4（自动 drain→enable→verify→
    plugin restart→converged annotation=4=allocatable=ppu-smi）✓；
  - **training（升档）**：14+4 → 12+8（增量 add4=[2,3]，不动
    已有 MIG 卡 0/1）✓；
  - **baseline 回切（降档）**：12+8 → 14+4（增量 del4=[2,3]）✓；
  - **隔离 ✓**：810E 全程 14+4 不动（无 label → manager
    disabled）；
  - **动态 MIG 可调度 ✓**：node2 切出的 MIG 实例 pod 调度成功
    （annotation `...-ppu-28u.4g48gb-7,...,49152,100`）；
  - **过程中发现并修复 4 个多机问题**（详见 G 节）：跨节点
    evict 误删（pods_on_cards 补 nodeName 过滤）、切分后 plugin
    不注册（当年 apply_changes 补 systemctl restart；现 Pod 模式
    由新 plugin 枚举周期自动注册，manager 仅对存量 systemd 单元
    保留 restart 兜底）、CRLF 污染
    （build 链 sed 规范化）、清 state 与旧 manager 竞态（修复
    版先 restart DS 再清 state）；80B 被旧版 manager 误删两次
    后恢复（gen 冒烟"收到" ✓）；
- **E.5 跨机 pp**（2026-12-23，vllm 0.27 双机 pipeline
  parallel 全链实测，**多机验收收官**）：
  - **形态**：双 Pod 各 `ppu: 1` hostNetwork（head=810E +
    worker=node2），ConfigMap 挂脚本；ray 集群
    （head `--node-ip-address` + worker `--address`）+
    `vllm serve --pipeline-parallel-size 2
    --distributed-executor-backend ray`；
  - **资产分发**（D 节）：模型 46G 内网 rsync + asllm 镜像
    37G（810E `/bmcp/images/asllm_2.2.1-post...tar` 直接
    tar 源，免重 export）scp 内网 55-59s + `ctr import
    --all-platforms` + retag `qwen4-devel`（import 的是
    原始长 tag，pod 引用短 tag，**必 retag**）；
    内网实测 bond5（13.69.130.x）445MB/s 最快；
  - **ray 集群 ✓**：2 节点 2 GPU（`ray status --verbose`
    两 Node，`0.0/2.0 GPU`）；
  - **vllm pp=2 ✓**：ray backend 双卡加载（rank0=810E、
    rank1=node2），`Application startup complete` +
    `:8001/v1/models` 注册 `qwen3next-80b-pp2`；
  - **gen 冒烟 ✓**：中文请求正常回复（30 in/57 out，
    `system_fingerprint: vllm-0.27.0-pp2`）；
  - **过程中修 6 个坑**（详见 G 节 E.5 段）：vllm 缺
    ray 后端、/dev/shm 64MB、head wait grep IP 恒 miss、
    worker exec 退出、kubelet 重启 plugin 重注册超时、
    eviction 误报删镜像（disk-pressure taint）。

**E.5 跨机 pp 注意**（vllm 双机 pipeline parallel 等）：

1. `NCCL_SOCKET_IFNAME=bond4`（**跨机不能 lo**；单机多卡
   才是 lo——810E 实测多网卡下 NCCL bootstrap 自动探测会
   挂死，见 DEPLOY.md §A.6.1；实测 bond4 即通，ray 通信
   走 13.69.130.x 网段）；
2. 两节点镜像/模型/驱动/SDK 版本严格一致（A 节 #3）；
3. **`--distributed-executor-backend ray` 必加**：vllm
   默认 mp 后端（单节点），报 `World size (2) is larger
   than available GPUs (1)`；
4. **/dev/shm 必扩**：pod 默认 64MB，vllm EngineCore 需
   160MB+，双 pod 加 `emptyDir{medium: Memory,
   sizeLimit: 2Gi}` 挂 `/dev/shm`；
5. **head 等 worker join 判据用节点计数**（`ray status
   --verbose | grep -c '^Node:'` ≥ 2）：`--verbose`
   只显示 node_id hash **不显示 IP**，grep IP 恒超时；
6. **worker 脚本必须保活**（尾部 `tail -f /dev/null`）：
   `ray start` daemon 化后脚本退出=容器退出=raylet 被杀；
   **禁 `exec ray status`**（跑完即退）。

- **E.6 混部双组并发**（2026-12-25，P1-3，TP4 跨机 +
  tp2pp2-mix 跨机双组同节点，**完成**）：
  - **调度层双组并存零冲突 ✓**：TP4（node1/node2 各
    ppu:2）+ mix（node1/node2 各 ppu:2）4 pod 并发调度全
    成功、**卡互斥无双占**（注解逐 pod 核对：TP4=0/2、
    mix=10/1，同节点 4 卡分属两组互不侵占）；TP4 在 mix
    启动期间服务正常（bench 2.4s）；**混部卡规划只需
    端口避让**（TP4: 8866/dist-init 5050；mix: 8865/
    dist-init 5051——sglang serve 内部 scheduler API
    占 5000，5000/5050 不可复用）；
  - **SIGKILL 残留毒节点（C.9/C.11 复现+重大扩展实锤）**：
    - **node1 事件（午前）**：昨日堵点三排障链的
      `--force` 清理残留（ppu-smi index 0/7/15 假
      util 100%+1MiB 无进程）→ mix worker PCCL init
      三连 hang（**含单组重启仍 hang——两组 PCCL
      冲突假说被否决**）→ 14:30 node1 reboot 全清；
    - **node2 事件（午后）**：排障中 `kill -9` mix
      worker + 双 `--force delete` mix head/worker →
      node2 卡 3/8 残留（假 util + reset 后 context
      显形 145MiB）；
    - **脏卡是节点级毒药（比"避让"认知更深一层）**：
      mix head 分到**干净卡 10/1**（nouse-ppu-uuid 避开
      残留 3/8）→ init 仍报 `HW under unreliable
      state` 退出——**PCCL ring build 扫全节点卡，
      碰任一残留卡即整组失败；避让无效，脏卡必须清**；
      TP4 warmup 同因 22 分钟无日志 hang；
    - 软 reset 复现 C.9 死路：`Modify device error due
      to previous errors`；**假 util 会消退但 context
      仍挡 init——ppu-smi 干净 ≠ 卡可用**；
  - **操作纪律强化（C.11 铁律再确认，本次排障作者
    自己踩坑）**：**禁 `kill -9`/`pkill -9` sglang；
    禁 `kubectl delete --force --grace-period=0`**
    ——hang/死锁进程一律普通 delete（SIGTERM 30s
    优雅退，驱动清理路径走完）；**动手前必查目标
    pod 实时注解确认占卡**（本次排障未查注解猜错卡，
    nouse 避错方向）；残留唯一可靠清法=整机 reboot；
  - **双组并发 bench ✓（P1-3 完成，干净环境收官）**：
    - 双组同时启动（15:36 apply → 15:41 双
      ready，**5 分钟两组并发冷启动**——同节点
      PCCL init/warmup 无互斥）；
    - **单独基线**（对照组 idle 待命，3 轮升温中
      round3）：TP4 3.02s/42.4 tok/s、mix
      3.16s/40.5 tok/s；
    - **并发压测**（两组同时压，3 轮）：TP4
      AVG 2.58s/50.0 tok/s（round3 2.36s/
      54.2）、mix AVG 3.20s/40.0 tok/s
      （round3 3.04s/42.1）；
    - **结论：双组并发衰减很小（对历史热态基线
      TP4 57.4/mix 45.8 约 6-13%，含升温口径
      差），RDMA bond_1-5 五通道带宽充裕，两组
      PCCL ring graph 各走各路无显著竞争；总吞吐
      单组 57.4 → 双组 ~90（+57%）——混部收益
      远大于衰减**；

## F. 验收清单

- [ ] A 节预检表 11 项全绿（cgroup 版本/containerd/kubelet 与基线一致）
- [ ] `kubectl get nodes` 新节点 Ready
- [ ] plugin DS Ready + serving 日志 + 节点 allocatable 出现 ppu 资源
- [ ] cgroup v1 节点：插件日志出现 `cgroup allow: scanning ...`（内置版）；方式一节点 `ppu-cgroup-allow` active（旧版）
- [ ] （可选）exporter `:9402/metrics` 有 ppu_up
- [ ] 测试 Pod 在新节点正常 open 设备（无 "driver is not loaded"）
- [ ] E.1/E.2 调度分布符合预期，无 Pending
- [ ] manager DS 单实例运行（无双跑），档位切换只影响目标节点

## G. 常见问题速查

| 现象 | 原因 | 处置 |
| --- | --- | --- |
| Pod 内 `driver is not loaded` / open EPERM | cgroup v1 设备白名单 | 方式二已内置（`--cgroup-allow`）；方式一起 ppu-cgroup-allow（DEPLOY.md §A.6） |
| NCCL/pccl init 挂死（无日志无超时） | 多网卡 bootstrap 探测 | `NCCL_SOCKET_IFNAME`（单机 lo/跨机 bond0） |
| privileged Pod 被拒 | HAMi webhook 硬编码拦截 | 不用 privileged（改走 cgroup-allow） |
| Pod Pending `Insufficient ppu` | plugin DS 未就绪/未上报 | `kubectl -n kube-system get pods \| grep ppu`、plugin Pod 日志、C 节验证三连；看 kubelet 日志 |
| 新节点 MIG 资源消失 | 官方插件枚举失败（或 Pod 内缺 PPU SDK lib） | 换自研 hami-ppu-device-plugin（DEPLOY.md 方式二 §2.4）；核对 DS 已挂宿主 SDK lib（§C.14） |
| manager 双跑/抖动 | systemd 版与 DS 并存（历史成因） | 已根治（2026-12-24）：双节点退役 systemd unit 已删，plugin/manager/exporter 全 Pod 部署 |
| 重启后 MIG 资源消失 / PPU Pod 卡 `UnexpectedAdmissionError` | `alixpu-mig-manager`（enabled，开机 `gpu-agent apply`）按 config.yaml custom-config（全 16 卡 mig-enabled: false）**主动清 MIG**——非纯驱动易失（DEPLOY.md §C.10 根因，2026-12-24 修正）；Pod 准入失败是终态 | DEPLOY.md §C.10 重启 SOP：停 exporter → 重建 MIG → recreate pods；持久 MIG 改 config.yaml（跨机 TP/PP 节点**勿改**——重启回整卡是 A.6.1 堵点三保护） |
| 切分报 `No MIG-enabled devices found` 但 `-mig 1` 报 in use | pg-exporter 持有 fd 挡启用（用户态报错误导） | 先 `systemctl stop gpu_exporter`（§C.10 ①） |
| Pod `Completed` + umd `HW under unreliable state` / `hggcErrorDevicesUnavailable` | PCCL 死锁进程被 `pkill -9` 强杀，实例 context + 硬件状态残留（§C.11） | 删 Pod 重试调度到干净实例；根治走 A.3 recreate-mig 或重启；**预防：死锁进程用容器级 stop，禁 pkill -9** |
| 卡 `ppu-smi -r` 报 active processes 但 Processes=None | 驱动 context 内部计数残留（§C.9/§C.11），reset 被挡死循环 | 实例级重建（A.3 recreate-mig）或整机重启 |
| 混部多组：干净卡上的组也 init 退出（`HW under unreliable state`）或 warmup 长时间无日志 | 同节点存在 SIGKILL 残留卡——**PCCL ring build 扫全节点卡，脏卡是节点级毒药，`nouse-ppu-uuid` 避让无效**（E.6 实锤，C.9/C.11 扩展） | 软 reset 死路（Modify device error）→ 整机 reboot；**预防：禁 kill -9/`--force` delete，hang 进程普通 delete；假 util 消退 ≠ 卡可用** |
| nerdctl 手工容器清理误杀 k8s 业务 Pod（exit 137） | `nerdctl ps` 列出全部容器含 k8s，按镜像 grep 未排除（§C.12） | 清理命令必须 `grep -v 'k8s://'`；受害 Never Pod 需 delete + re-apply |
| 重启后 MIG Pod 调度成功但容器报 `No accelerator` / `Failed to infer device type` | plugin 启动早于 MIG 重建，只注册整卡资源（旧版不会动态增发 MIG 资源，§C.10 ③） | 新镜像 DS 约 1 个枚举周期（~30s）自动增发；未收敛则 `kubectl -n kube-system rollout restart ds/ppu-mig-device-plugin-ds`，核对 serving 含 `ppu-28u.4g48gb (4 devices)` |
| 疑似"注入失败"：pod spec 里无 CUDA_VISIBLE_DEVICES/设备挂载 | kubelet 的 device plugin 注入在 **CRI 层**，pod spec 永远是裸的（§C.10 排障铁律） | `kubectl exec <pod> -- env \| grep VISIBLE` 验证；或读 kubelet checkpoint 的 `AllocResp` |
| 官方 ack-ppu-exporter 报 `libdcgm.so.4 not found` | dcgm-shim 文件名 .so.4 但 SONAME=libdcgm.so.3，ldconfig 不收录 | sed 等长 patch 副本 + cp 进 `/usr/lib/x86_64-linux-gnu` + ldconfig（§C.13 三坑）；或直接用自研 exporter |
| 定向测试 Pod 被 webhook 拒：`pod has node assigned` | HAMi webhook 拒带 `nodeName` 的 PPU Pod（绕过 extender） | 改 `nodeSelector: kubernetes.io/hostname: <node>`（E 节铁律） |
| worker 节点 plugin 无 layout 注解 / exporter 无分配层 | 无 `admin.conf`（kubeadm 只在 control-plane 生成），旧 unit 默认 kubeconfig 不存在 → annotator=nil 静默降级 | C.0 受限 SA kubeconfig（`ppu-node-rbac.yaml`）；Pod 模式由 DS 挂 `/etc/kubernetes/ppu-node.conf`（检查节点文件在位） |
| exporter 报他节点 pod（Prometheus 双计） | v2 分配层拉全集群 pod 无节点过滤 | 升 v2.1（`--field-selector spec.nodeName`，`--node-name` 默认 hostname） |
| 受限 SA exporter 仍无 layout/applied 族 | ClusterRole 漏 `nodes list` → `get nodes -o name`（node_name 自动检测）403 静默失败 | RBAC 补 `list` verb（v2.1 起 `--node-name` 默认 hostname 不再依赖该调用） |
| 批量并发创建 N 副本就绪慢（~30s/个），`BindingFailed: node lock contention` 刷屏 | HAMi 节点锁设计：bind 后节点锁 30s 防并发双占，同节点绑定串行化 | **非故障**：等 N×30s；急用分批创建或临时 `hami.io/node-scheduler-policy: spread`；勿重启 scheduler（会丢锁重赛） |
| node2 manager 误删 810E 的整卡 Pod（跨节点驱逐） | manager `pods_on_cards` 拉全集群 pod 无 nodeName 过滤，两节点卡号重叠（都有卡 0/1）时误判"占用目标卡" | 已修（manager.py 补 `spec.nodeName != node` 跳过）；多机上线前必用修复版 |
| 跨机 TP/PP 首个集合 kernel hang（RAS `kernel begins at 0 may hang in polling`）或 worker all_reduce 崩 `NCCL error` | **节点任一卡处于 MIG mode 即破坏 PCCL 全局 ring graph**（无进程、不在通信组也断链；DEPLOY.md §A.6.1 堵点三，双节点 TP4 决定性实验实锤） | 跨机 TP/PP 节点禁开 MIG mode：先 `systemctl stop gpu_exporter` 再 `ppu-smi -i N -mig 0`；MIG 节点只跑单机推理 |
| manager 切分成功但新 MIG 未注册（allocatable 无新资源，Pod Pending） | 旧版 plugin 不会动态增发 MIG 资源（§C.10③） | Pod/DS 模式新 plugin 约 30s 自动注册（verify 已放行）；未收敛 `rollout restart ds/ppu-mig-device-plugin-ds`；manager 仅对存量 systemd 单元保留 restart |
| 远端跑 .sh 报 `$'\r': command not found` 逐行炸 | repo 在 Windows 工作区（git autocrlf）→ put 上去的脚本带 CRLF | build 链已加 `sed -i 's/\r$//'` 规范化（打包前统一 LF）；手工 put 的 .sh 到远端先 sed 一遍 |
| 修 manager 后清 error state 反而业务 Pod 被删（二次事故） | 竞态：旧版 manager 还在 30s 循环，state 被清后立刻走 apply（带着旧 bug） | **顺序铁律：先 restart DS（换修复版）→ 再清 state**；清 state 用 `kubectl annotate node <n> <key>-`（带 node 前缀，漏前缀静默失败） |
| 跨机 pp vllm 报 `World size (2) is larger than the number of available GPUs (1)` | vllm 0.27 默认 mp 后端（单节点），ray 集群两卡不可见 | serve 必加 `--distributed-executor-backend ray` |
| vllm EngineCore 报 `Insufficient space in /dev/shm: 160 MiB required, 64 MiB free` | k8s pod 默认 /dev/shm 64MB | 双 pod 加 `emptyDir{medium: Memory, sizeLimit: 2Gi}` 挂 `/dev/shm` |
| head 等 worker join 恒超时（750s 后单节点 serve 报错退出） | `ray status --verbose` 只显示 node_id hash **不显示节点 IP**，`grep <IP>` 恒 miss | wait 判据改节点计数：`ray status --verbose \| grep -c '^Node:'` ≥ 2 |
| worker pod 秒 Completed（join 后容器退出，raylet 被杀） | worker.sh `exec ray status --verbose`：exec 替换 shell，跑完即退，`; tail -f` 在 exec 后永不执行 | 去 exec；脚本尾部 `tail -f /dev/null 2>/dev/null \|\| sleep infinity` 保活 |
| kubelet 重启后 PPU Pod Pending `Insufficient ppu` + plugin 日志循环 `re-register ... DeadlineExceeded` | kubelet 重启清空 device plugin registry，plugin 持旧 kubelet.sock 重注册超时，allocatable 丢失 | `kubectl -n kube-system rollout restart ds/ppu-mig-device-plugin-ds`（重连新 sock，serving 日志恢复 14+4）；**SOP：重启 kubelet 后必查 plugin serving** |
| node2 反复 `node.kubernetes.io/disk-pressure` taint + 刚 import 的大镜像被删（盘仅 48%） | kubelet eviction manager 误报 ephemeral-storage 压力 → eviction 触发 imageGC 删"未使用"镜像（刚 import 无 pod 引用必中招）；多轮 import→删→import 死循环 | kubelet config 调宽 `evictionHard: {nodefs.available: 5Gi, ...}` + `imageGCHighThresholdPercent: 95`；import 完立即起 pod（in-use 保护）；taint 手动 `kubectl taint node <n> node.kubernetes.io/disk-pressure-` |

---

版本：v1.9（2026-12-25，E.6 混部双组并发（P1-3 完成）：
调度层零冲突+端口避让规划+双组并发 bench——**衰减 6-13%
（含升温口径差），总吞吐 +57%（57.4→~90 tok/s），混部
收益远大于衰减**；**SIGKILL 残留节点级毒药实锤**——
C.9/C.11 复现+扩展：干净卡上的组也被拖死（ring build 扫
全节点卡，避让无效）、假 util 消退 ≠ 卡可用、软 reset
死路、唯一清法=整机 reboot；操作纪律强化（禁 kill -9/
`--force` delete、hang 进程普通 delete、动手前必查实时
注解））。
v1.8（2026-12-24，E.3b ppu:2 多卡并发矩阵全绿（P1-2：
6 并发互斥/占满/溢出/回落 + 卡对模式与核对铁律）；plugin/
manager/exporter 全 Pod 化收官——双节点退役 systemd unit
已删，exporter DS 恢复（9402 双节点 535/515 指标））。
v1.7（2026-12-24，MIG 重启丢失根因修正：非纯驱动易失——
`alixpu-mig-manager.service`（enabled oneshot）开机
`gpu-agent apply` 按 config.yaml custom-config（全 16 卡
mig-enabled: false）主动清 MIG；持久化=改该配置，跨机 TP/PP
节点保持全整卡勿改（A.6.1 堵点三保护）；G 节根因列同步修正）。
v1.6（2026-12-24，E.2 补 m7 topology-aware 实测：ppu:2
落 ICN2 对 ppu-8+11@200 分、ppu:1 反向落边缘 ppu-9@209 分，
决策分+hint 可解释；G 节 +1 速查行：跨机 TP/PP 节点禁开 MIG
mode——双节点 TP4 决定性实验实锤 MIG mode 卡断 PCCL 全局
ring（DEPLOY.md §A.6.1 堵点三））。v1.5：E.5 跨机 pp 收官：vllm 0.27 双机
pipeline parallel（ray backend）全链实测，ray 集群 2 节点
2 GPU、pp=2 双卡加载、:8001 服务 + gen 冒烟全绿；G 节 +6
速查行（ray 后端/dev-shm/wait 判据/worker 保活/plugin
重注册/eviction 误报删镜像）。v1.4：E.4 档位切换双档全链；
v1.3：E.3 多副本并发分布；v1.2：E.2 调度策略矩阵；
v1.1：node2 `3028051601.cloud.j03.a3r301` 纳管回填；v1（2026-12-16）
基于 810E 单节点实测基线编写）。
