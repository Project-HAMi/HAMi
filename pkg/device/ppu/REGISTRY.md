# PPU 镜像仓库交付与部署映射（v2.11.0-ppu.2）

> 适用范围：内网镜像仓库 `registry.pubdev.cloud/ai-platform`。本文固化
> PPU 发行版各镜像/chart 的仓库 tag、digest、来源本地名与 K8s 部署对象；
> 离线包安装见 [charts/hami/OFFLINE-INSTALL.md](../../../charts/hami/OFFLINE-INSTALL.md)，
> 新节点纳管见 [NODE-ADD.md](NODE-ADD.md)。

## 1. 仓库与认证

- 仓库根：`registry.pubdev.cloud/ai-platform`（Harbor，私有项目，匿名
  拉取返回 `401 Bearer ... scope="repository:...:pull"`）。
- 凭证使用占位符 `<user>` / `<password>`，**禁止把真实密码写入仓库、
  清单、Helm values 或日志**：
  - Helm：`helm registry login registry.pubdev.cloud -u <user> --password-stdin`
  - 节点 containerd：配置该仓库凭证后 `ctr -n k8s.io images pull ...`；
    或创建 K8s `docker-registry` Secret：
    ```bash
    kubectl -n kube-system create secret docker-registry regcred \
      --docker-server=registry.pubdev.cloud \
      --docker-username=<user> --docker-password=<password>
    ```
  - chart Pod 通过 `global.imagePullSecrets` 引用 Secret；独立 DS 清单
    在 Pod spec 中加 `imagePullSecrets: [{name: regcred}]`。
- 节点网络：`registry.pubdev.cloud` 需在每台节点可解析且可达。本环境
  810E DNS 解析公网入口 `14.18.99.238`；若节点默认解析到不可达内网
  入口 `172.16.4.16`（node2 曾出现），需在节点 `/etc/hosts` 写入实际
  可达入口（或使用内网可达的 registry 入口）。
- 版本号约定：镜像/Chart appVersion 统一为 `v2.11.0-ppu.2`，Chart
  version 为不带 `v` 的 `2.11.0-ppu.2`；`asllm-ppu` 推理镜像使用完整
  版本链 tag（见下表）。

## 2. Tag 总表

| 组件 | 仓库 tag（`registry.pubdev.cloud/` 后路径） | digest | 来源本地名 / 离线包 | 部署对象与方式 |
|---|---|---|---|---|
| HAMi 控制面（scheduler extender + admission webhook） | `ai-platform/hami-ppu:v2.11.0-ppu.2` | `sha256:6b6edb07eecb414cc0b106ab6649cea1a8f2a212e8d8de2933477ba8a9ac38fa` | 本地 `docker.io/projecthami/hami:v2.11.0-ppu.2`；离线包 `hami_v2.11.0-ppu.2.image.tgz` | Helm Release `hami`（`kube-system`），部署 chart `oci://registry.pubdev.cloud/ai-platform/hami-ppu:2.11.0-ppu.2` |
| PPU device plugin / exporter | `ai-platform/hami-ppu-device-plugin:v2.11.0-ppu.2` | `sha256:728ced80543049379bd54823f17d8f44d0a315d8b03956b2d23201b185394a7b` | 本地 `docker.io/library/hami-ppu-device-plugin:v2.11.0-ppu.2`；离线包 `images/hami-ppu-device-plugin-v2.11.0-ppu.2.tar` | DS `ppu-mig-device-plugin-ds`（`plugin` 容器）+ DS `ppu-smi-exporter-ds`（`exporter` 容器复用同一镜像） |
| MIG manager 运行时（仅 nsenter 启动器） | `ai-platform/hami-ppu-manager-runtime:v2.11.0-ppu.2` | `sha256:07989b62406d94f7ba1619aeb83f3e64901ca526e5779e7b0aa911eac18bec9c` | 本地 `docker.io/library/hami-scheduler:ppu-test` | DS `ppu-mig-manager`，由 `pkg/device/ppu/scripts/ppu-mig-ds-deploy.sh` 部署 |
| Qwen4 推理镜像（sglang/vllm） | `ai-platform/asllm-ppu:2.2.1-post.qwen4.devel-pytorch2.13.0-ubuntu24.04-sail2.2.0-cuda13.0-sglang0.5.22-vllm0.27.0-py312` | `sha256:c0539838149479c11ee1f90147b497570f8bf5bdd55586ce6ae309677ea0dcaa` | 本地别名 `docker.io/library/asllm:qwen4-devel`；OSS `asllm_2.2.1-post.qwen4.devel-...tar` | 业务推理 Pod/Deployment（`examples/ppu/qwen4-*.yaml`、`qwen3next-*.yaml`），非 HAMi chart/节点组件 |
| HAMi PPU Helm Chart | `ai-platform/hami-ppu`（OCI tag `2.11.0-ppu.2`） | `sha256:882c02a265bb1625353d97fe15cf15e0dd5bf7976be51028b08b8ec35d65a2d4` | 由 `charts/hami` 重打包（`hami-ppu-2.11.0-ppu.2.tgz`） | Helm OCI 安装/升级，见 §3 |

**关键点**：

- exporter **无独立镜像**：`ppu-smi-exporter-ds` 复用
  `hami-ppu-device-plugin` 镜像，通过 `hostPID`+`privileged`+`nsenter`
  在宿主 PID 1 命名空间执行 `/root/ppu-test/ppu-smi-exporter.py`；宿主
  脚本不在镜像内，必须随节点脚本一并落盘。
- manager 镜像只提供带完整 `util-linux nsenter` 的启动环境；manager /
  planner / ctl 脚本仍在宿主 `/root/ppu-test/`。
- 推理镜像 `asllm-ppu` 为 36.69 GiB 大镜像，首次经 10Mbps 出口推送
  耗时约 5 小时；manifest 未提交前 registry 查询返回 404，使用前按上表
  digest 校验。

## 3. 控制面部署（Helm OCI）

推送的 `hami-ppu:2.11.0-ppu.2` 由仓库 `charts/hami` 重打包而来，固化默认值：

- `Chart.yaml`：`name: hami-ppu`、`version: 2.11.0-ppu.2`、
  `appVersion: 2.11.0-ppu.2`；
- `values.yaml`：
  - `nameOverride: hami`（保持资源名 `hami-scheduler`/`hami-webhook` 与
    `app.kubernetes.io/name: hami` 标签，ServiceMonitor 选择器不变）；
  - `devicePlugin.enabled: false`（PPU 设备上报由独立
    `hami-ppu-device-plugin` DS 承担）；
  - `scheduler.extender.image`：
    `registry.pubdev.cloud/ai-platform/hami-ppu:v2.11.0-ppu.2`；
  - `scheduler.kubeScheduler.image`：
    `registry.aliyuncs.com/google_containers/kube-scheduler:v1.28.15`；
  - `scheduler.patch.imageNew`：
    `registry.aliyuncs.com/google_containers/kube-webhook-certgen:v1.6.9`。

```bash
# 1) 登录 registry（OCI 拉取同样需要凭证）
helm registry login registry.pubdev.cloud -u <user> --password-stdin

# 2) 安装/升级（release 名固定 hami，保持与存量资源及监控标签一致）
helm upgrade --install hami \
  oci://registry.pubdev.cloud/ai-platform/hami-ppu \
  --version 2.11.0-ppu.2 -n kube-system --wait

# 3) 如节点不能直接拉私有仓库，加 imagePullSecrets
helm upgrade --install hami \
  oci://registry.pubdev.cloud/ai-platform/hami-ppu \
  --version 2.11.0-ppu.2 -n kube-system --wait \
  --set global.imagePullSecrets[0]=regcred

# 4) 验收
helm get manifest hami -n kube-system | grep -E 'image:'
# 期望含 hami-ppu:v2.11.0-ppu.2、kube-scheduler:v1.28.15、kube-webhook-certgen:v1.6.9
kubectl -n kube-system get pods | grep -E 'hami-(scheduler|webhook)'
# 期望 hami-scheduler-* 2/2 Running、hami-webhook-* 1/1 Running
```

> 完全离线环境仍可使用离线包 `hami-2.11.0.tgz` + `values-ppu.yaml`
> （流程见 `charts/hami/OFFLINE-INSTALL.md`）；两种方式不要混用不同版本。

## 4. 节点级三件套部署（PPU 节点）

**前置**（每台 PPU 节点；新节点见 `NODE-ADD.md §C.0/C.14`）：

- 宿主 `/root/ppu-test/` 脚本：
  `ppu-smi-exporter.py`、`ppu-mig-manager.py`、`ppu-mig-planner.py`、
  `ppu-mig-ctl.sh`（离线包 `install.sh` 会安装并软链 `/usr/local/bin/ppu-mig-ctl.sh`）；
- `/etc/kubernetes/ppu-node.conf` 受限 kubeconfig（plugin annotator 必需）；
- 宿主 PPU SDK lib `/opt/pg1/targets/x86_64-linux/lib`（MIG 识别必需，
  DS 挂入容器 `/opt/ppu-sdk/lib`）。

**镜像准备**（两种方式二选一；现有 DS 清单仍引用本地名，便于离线包兼容）：

```bash
# 方式 A：从 registry 拉取后映射到清单本地名
ctr -n k8s.io images pull --user <user>:<password> \
  registry.pubdev.cloud/ai-platform/hami-ppu-device-plugin:v2.11.0-ppu.2
ctr -n k8s.io images tag \
  registry.pubdev.cloud/ai-platform/hami-ppu-device-plugin:v2.11.0-ppu.2 \
  docker.io/library/hami-ppu-device-plugin:v2.11.0-ppu.2

# manager 运行时（仅启动器）
ctr -n k8s.io images pull --user <user>:<password> \
  registry.pubdev.cloud/ai-platform/hami-ppu-manager-runtime:v2.11.0-ppu.2
ctr -n k8s.io images tag \
  registry.pubdev.cloud/ai-platform/hami-ppu-manager-runtime:v2.11.0-ppu.2 \
  docker.io/library/hami-scheduler:ppu-test

# 方式 B：离线包/导出 tar
# ctr -n k8s.io images import images/hami-ppu-device-plugin-v2.11.0-ppu.2.tar
# ctr -n k8s.io images import <manager-runtime.tar>
```

**部署 DS**（集群级；首次 apply 前确保旧 systemd 单元已停用，防双跑）：

```bash
# device plugin + ppu-smi-exporter（两者都复用 device-plugin 镜像）
kubectl apply -f examples/ppu/ppu-device-plugin-ds.yaml
kubectl apply -f examples/ppu/ppu-smi-exporter-ds.yaml

# MIG manager（SA/RBAC/Secret/DS + 宿主 kubeconfig；master 跑一次）
bash pkg/device/ppu/scripts/ppu-mig-ds-deploy.sh

# 验收
kubectl -n kube-system get ds | grep -E 'ppu-mig-device-plugin-ds|ppu-smi-exporter-ds|ppu-mig-manager'
kubectl -n kube-system get pods -l app.kubernetes.io/component=hami-ppu-device-plugin -o wide
kubectl logs -n kube-system -l app.kubernetes.io/component=hami-ppu-device-plugin --tail=3 | grep serving
curl -s 127.0.0.1:9402/metrics | grep ppu_up
```

**升级/回滚**：先更新节点镜像 tag（方式 A/B），再滚动：

```bash
kubectl -n kube-system rollout restart ds/ppu-mig-device-plugin-ds
kubectl -n kube-system rollout restart ds/ppu-smi-exporter-ds
# 宿主脚本同步更新后需重启 manager DS（nsenter 执行宿主脚本）：
kubectl -n kube-system rollout restart ds/ppu-mig-manager
```

> 若希望 DS 清单直接引用 registry 完整名，可用
> `kubectl -n kube-system set image ds/ppu-mig-device-plugin-ds plugin=registry.pubdev.cloud/ai-platform/hami-ppu-device-plugin:v2.11.0-ppu.2`
> （`ppu-smi-exporter-ds` 容器名 `exporter`、`ppu-mig-manager` 容器名
> `manager` 同理）；使用私有仓库时同时补 `imagePullSecrets`。

## 5. 推理镜像部署（asllm-ppu）

`asllm-ppu` 是业务推理镜像，不参与 HAMi 控制面/节点三件套的 Helm/DS
部署，按业务 Pod 清单消费：

```bash
# 拉取并按清单别名映射（或直接把 Pod image 改成 registry 完整名）
ctr -n k8s.io images pull --user <user>:<password> \
  registry.pubdev.cloud/ai-platform/asllm-ppu:2.2.1-post.qwen4.devel-pytorch2.13.0-ubuntu24.04-sail2.2.0-cuda13.0-sglang0.5.22-vllm0.27.0-py312
ctr -n k8s.io images tag \
  registry.pubdev.cloud/ai-platform/asllm-ppu:2.2.1-post.qwen4.devel-pytorch2.13.0-ubuntu24.04-sail2.2.0-cuda13.0-sglang0.5.22-vllm0.27.0-py312 \
  docker.io/library/asllm:qwen4-devel

# 示例：选一个与硬件/MIG 布局匹配的清单
kubectl apply -f examples/ppu/qwen4-35b-a3b-int8-mig-pod.yaml
# 其他形态：qwen4-35b-mig2-tp2-pod.yaml、qwen4-35b-a3b-int8-tp2pp2-cross-node*.yaml、
#           qwen4-35b-a3b-int8-tp4-cross-node-rdma.yaml、qwen3next-*.yaml
```

要点：Pod 通过 `limits: alibabacloud.com/ppu`（或 MIG 资源名）向 HAMi
申请设备，按示例挂载模型 `/bmcp/models`、`/dev/alixpu-caps*`、
`/dev/alixpu_sep`；sglang/vllm 的启动参数、模型路径与资源规格以对应
`examples/ppu/*.yaml` 为准。tag 中 `pytorch2.13.0`、`cuda13.0`、
`sail2.2.0`、`sglang0.5.22`、`vllm0.27.0`、`py312` 与镜像内环境严格对应，
升级任一组件需同时更新镜像 tag 并重新校验 digest。

## 6. 发布/校验命令（运维复现）

```bash
# 推送节点级/控制面镜像（ctr；--platform 固定 amd64）
ctr -n k8s.io images push --user <user>:<password> --platform linux/amd64 \
  --max-concurrent-uploaded-layers 8 \
  registry.pubdev.cloud/ai-platform/hami-ppu:v2.11.0-ppu.2 \
  docker.io/projecthami/hami:v2.11.0-ppu.2

# 推送 Helm chart（OCI artifact）
helm push hami-ppu-2.11.0-ppu.2.tgz oci://registry.pubdev.cloud/ai-platform

# 查询/校验（需凭证；私有仓库未带凭证返回 401）
helm show chart oci://registry.pubdev.cloud/ai-platform/hami-ppu --version 2.11.0-ppu.2
```

已完成推送并校验的 digest 见 §2 总表；如重新推送，需同步更新本表与
对应离线包说明中的 digest，避免文档与仓库不一致。
