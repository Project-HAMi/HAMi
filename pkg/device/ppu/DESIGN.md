# HAMi 阿里 PPU 设备后端设计文档（评审稿）

> 状态：已实施 + 810E 真机验收（v3.3，真机验收版）
> 范围：`pkg/device/ppu`（新增）+ 注册接线（注册式追加，无核心调度逻辑变更）
> 参考：HAMi v2 源码（本仓库）；阿里云官方文档（见 §2）；RUNE 生态文档
> `docs.poxiaoshi.cn/ecosystem/aliyun/device-plugin/{install,scheduling,mig}`（见 §2）
>
> v3 修订（对照源码核验）：① MIG 规格计数修正为 14 种（RUNE 原文 2+3+9，含整卡
> 共 15 个资源）；② 节点分配注解更正为 `hami.io/vgpu-node`（`util.AssignedNodeAnnotations`，
> 原文 `hami.io/predicate-node` 为不存在的 key）；③ `InitPPUDevice` 签名改为双返回值
> （原文单返回值与"init 返回 error"自相矛盾）；④ 新增 §6.8 extender managedResources
> （原文改动清单遗漏 `_helpers.tpl` 注册，含 `ignoredByScheduler: false` 决策）；
> ⑤ §6.4 收紧"已运行 Pod 不受影响"的成立条件并补记账连续性风险。
>
> v3.1 补充（阿里云官方组件文档）：
> `help.aliyun.com/zh/ack/product-overview/ack-ppu-device-plugin` 公布的 allocatable
> 示例恰为 14 种 MIG 规格，与 RUNE 档位表 2+3+9 逐一对应，实锤 §2.1 计数；全量
> 清单补入 §2.1，`devices.ppu.customresources` 据此升级为**默认预置官方清单**
> （§5/§6.8），漏配风险压缩至"官方未公布的新规格"一种情形。
>
> v3.2 实施修订（编码阶段核验 score.go 后修正 Type 承载方案，见 §4.4a）：
> ① `ContainerDeviceRequest.Type` 必须取 CommonWord `"PPU"` 而非规格标识——
> `score.go:104` 以 `device.GetDevices()[k.Type]` 解析后端、`node_policy.go:120-121`
> 以 PodDevices 的 key 查 DevicesMap，两处硬性要求 request.Type / pd key =
> DevicesMap 的 key（= CommonWord）。规格信息改由 `Fit` 从 Pod 容器资源推导
> （`requestSpec`），并新增 **Pod 级单规格约束**（§4.3，admission 强制）；
> ② 注解 Type 字段（`ContainerDevice.Type`）与 `DeviceInfo.Type` 仍为规格标识
> （§4.4 原方案不变）——两套 Type 各司其职：请求侧（调度框架约定）vs 记账侧
> （注解可还原规格）；
> ③ `MutateAdmission` 承担 Pod 级规格一致性校验与值校验（fail-closed 前移到
> admission，`webhook.go:114-118` 对 MutateAdmission 返回 error 直接拒绝）。
>
> 实施进度（v3.2）：编码完成——`pkg/device/ppu/device.go`（全部接口）+
> `device_test.go`（§7.1 全部用例）+ config.go 三处接线 + chart 三文件
> （values.yaml `devices.ppu` 默认预置 §2.1 官方 14 种 MIG 清单 /
> device-configmap.yaml 渲染 ppu 块 / `_helpers.tpl` managedResources 注册
> `ignoredByScheduler: false`）。待办：Go 工具链到位后跑 §7.3 回归与
> chart 渲染验证；真机验收依赖用户提供 PPU 810E 环境（§7.2）。
>
> v3.3 真机验收（2026-12-10，PPU-ZW810E × 16 实机）：
> ① 修复 `device.go:168` 编译错误——`klog.WarningS` 首参按签名须为 error，
> 原码误传 string，改用 `klog.Warningf`；
> ② 整卡调度全链路实测通过（单卡/多卡/超卖拒绝/节点摘除自愈），实测记录
> 见 §7.4；
> ③ 上游限制实测确认：`ack-ppu-device-plugin` v1.4.0 为 M890P 发布，在
> 810E 上 MIG 设备枚举失败（`error getting mig device name handle: Not
> Found`），无法上报 MIG Extended Resource——810E 的 MIG 端到端调度被上游
> 组件阻塞，HAMi 侧识别/降级行为已单独验证正确（§7.4）；
> ④ 调优实测：节点锁无外部释放方（awsneuron 模式），同节点 PPU Pod 串行
> 粒度 = `HAMI_NODELOCK_EXPIRE`（chart `scheduler.nodeLockExpire`，默认
> 5m）。实测 30s 配置下背靠背调度间隔 33s；生产建议按吞吐显式调小。
>
> v3.4 自研补位（2026-12-10，810E MIG 端到端打通）：
> ① 新增 `cmd/hami-ppu-device-plugin`（自研 MIG 上报插件，§7.4a）——
> ppu-smi 子进程枚举 GI/CI → 按规格上报 Extended Resource → Allocate
> 返回挂载 + `PPU_MIG_VISIBLE_DEVICES`，绕过上游插件 810E 枚举缺陷；
> ② 两条路径实测通过：default-scheduler 直调（10s Running）与 HAMi
> 完整链路（`hami.io/ppu-devices-allocated` 注解 + bind，容器注入
> `PPU_MIG_VISIBLE_DEVICES=0:0:0` + `/dev/alixpu_ppu0`）；
> ③ 关键发现：**HAMi 的 MIG 路径不 patch pod volumeMounts**（与整卡
> 不同），容器设备挂载完全依赖 device plugin 的 Allocate 响应——
> 自研插件正确补位；
> ④ 遗留风险三条见 §7.4a（整卡/MIG 混布、env 约定未经 libcuda 验证、
> HAMi 分配粒度为实例数）。
>
> v3.5 接管模式（2026-12-10，混布冲突消除）：
> ① 插件升级 v2：`--report-whole-cards` 接管模式——整卡（非 MIG 卡）
> + MIG 全量上报，**MIG 已切卡从整卡清单剔除**，替代
> ack-ppu-device-plugin（DS 停用）；
> ② 数据源升级：`ppu-smi -L` 单次枚举（卡清单 + MIG 实例
> **MIG-uuid**——与 NVIDIA MIG UUID 格式完全一致），
> `mig -lci` 对齐 GI/CI；
> ③ env 注入双保险：`CUDA_VISIBLE_DEVICES=MIG-<uuid>`（NVIDIA
> 惯例，CUDA 兼容层若支持直接生效）+
> `PPU_MIG_VISIBLE_DEVICES=<ppu>:<gi>:<ci>`（自研约定）；
> ④ 实测：`ppu: 15`（卡 0 剔除）+ `ppu-28u.4g48gb: 2` 并存；
> 整卡 Pod 分到卡 14（避开 MIG 卡 0）、MIG Pod 分到卡 0，
> 并存 Running 无冲突（§7.4a）。
>
> v3.6 插件 v2.1 稳定性自愈 + aiast 协同验证（2026-12-10）：
> ① 线上事故：v2 接管运行 ~40min 后整卡资源归零（`ppu: 0`，
> MIG 资源正常）——kubelet 13:05:47 断开整卡 ListAndWatch 流
> （日志 `ListAndWatch ended unexpectedly`），插件 handler 静默
> 退出（无日志、无自愈），kubelet 断流后不重连、需插件重新
> Register——双方死锁，channel 积压满，资源僵尸；
> ② v2.1 修复：ListAndWatch 退出发信号 → **watchdog 自动
> re-register**（指数退避 1s→30s，业界标准自愈模式）+
> Update 清单去重（未变不推送）+ channel full/Error 级日志；
> 单测 3 项新增（退出信号/stop 退出/Update 去重）；
> ③ aiast（灵骏AI助手）协同三场景实测通过：故障隔离
> （cordon + `aiph-unschedulable` 污点 → Pod Pending）/
> 节点自愈（uncordon 后 20s 恢复调度）/**锁持有中驱逐
> （pod 强删后后继 pod 5s 调度成功——无死锁**，HAMi 对
> pod 删除事件及时清理锁/记账）；
> ④ 灵骏组件评估：ack-ppu-exporter（K8s 版监控）与裸机
> pg-exporter（DCGM 兼容指标导出 PPU）为风险 2 的生产验证
> 工具——per-GI 静态指标（SM_CLOCK 按 `GPU_I_ID` 分裂）可用，
> 动态指标（GPU_UTIL/FB_USED）在 MIG 卡缺失（与 device plugin
> 同款 810E MIG device 层 API 缺失模式）；lingjun-cni/Netpila
> 纯网络面正交；aiast 见 ③。
>
> v3.6b 多实例 Allocate 修复（2026-12-10，同日）：
> ① 插件 Allocate 缺陷修复：多实例（`ppu-28u.4g48gb: 2` 等）
> 进同一容器时 env 被最后一个实例**覆盖**（应为逗号列表）+
> `/dev/alixpu`、`/dev/alixpu_ctl` 共享设备重复挂载——修复为
> **env 聚合**（`CUDA_VISIBLE_DEVICES=MIG-<uuid1>,MIG-<uuid2>`、
> `PPU_MIG_VISIBLE_DEVICES=0:0:0,0:4:0`）+ **mounts 按
> (hostPath, containerPath) 去重**；单测 +2
> （`TestAllocateMultiMIGSameCard` / `TestAllocateMultiWholeCards`）；
> ② 多实例实测（810E，卡 0 双 MIG 全进一个容器）：Pod 2s
> Running，env 双实例逗号聚合，共享设备各挂载一次；
> ③ 记账与超卖复核：`Fit` 逐实例扣减
> （`slices.Backward` 倒序遍历，注解后缀 `-<N>` 为**实例索引**
> 而非数量，两条注解 = 两实例）——第二个 `: 2` 请求被 HAMi
> 正确拒绝（`Insufficient ppu-28u.4g48gb`），**无超卖**。

---

## 1. 背景与目标

阿里云灵骏节点池提供真武 PPU 算力，官方组件 `ack-ppu-device-plugin` 已在 ACK 上完成
设备发现、资源上报、MIG 切分与容器挂载。目标是让 HAMi 调度器接管 PPU 的**调度决策层**，
获得跨芯片统一调度、quota 限额、抢占与碎片整理能力；设备层继续复用阿里官方组件。

**非目标**（第一版明确不做）：

- 不实现 HAMi 侧 PPU device plugin（驱动接口私有，挂载归阿里组件）
- 不做 PPU 的显存/算力细粒度切分（无 libvgpu 类劫持层，MIG 已由阿里提供）
- 不做 per-MIG-规格的 ResourceQuota（见 §8 P3、§9 开放问题）
- 不接 NUMA refit（`numa_refit.go`）与超 Pod（superpod）体系

---

## 2. 外部观察：阿里 PPU 生态（来自官方文档）

### 2.1 组件与资源模型

- `ack-ppu-device-plugin` v1.4.0（2026-08 发布，支持 M890P）：官方声明
  "原生支持机内设备拓扑感知调度与 MIG 调度"，遵循社区 Device Plugin 标准。
- 节点资源（共 15 个 Extended Resource，由设备插件上报；上限为档位表的
  14 种 MIG + 1 种整卡）：

  | 资源名 | 含义 |
  |---|---|
  | `alibabacloud.com/ppu` | 整卡 |
  | `alibabacloud.com/ppu-{N}u.{M}g{K}gb`（14 种） | MIG 实例，如 `ppu-1u.2g24gb`、`ppu-16u.4g48gb`、`ppu-64u.4g48gb` |

  命名规律：`{算力份数}u.{显存份数}g{显存容量}gb`。节点上实际存在哪些规格由驱动侧
  切分配置决定，**动态可变**。

- **官方 MIG 规格全量清单**（v3.1 补入，来源：阿里云官方组件文档
  `help.aliyun.com/zh/ack/product-overview/ack-ppu-device-plugin` 的 allocatable
  示例，v1.4.0/M890P；与下方 RUNE 档位表 2+3+9 逐一对应，全部匹配 §4.3 正则）：

  | # | 资源名 | 档位 |
  |---|---|---|
  | 1 | `alibabacloud.com/ppu-1u.2g24gb` | 2g24gb |
  | 2 | `alibabacloud.com/ppu-12u.2g24gb` | 2g24gb |
  | 3 | `alibabacloud.com/ppu-16u.2g24gb` | 2g24gb |
  | 4 | `alibabacloud.com/ppu-4u.1g12gb` | 1g12gb |
  | 5 | `alibabacloud.com/ppu-8u.1g12gb` | 1g12gb |
  | 6 | `alibabacloud.com/ppu-1u.4g48gb` | 4g48gb |
  | 7 | `alibabacloud.com/ppu-2u.4g48gb` | 4g48gb |
  | 8 | `alibabacloud.com/ppu-3u.4g48gb` | 4g48gb |
  | 9 | `alibabacloud.com/ppu-4u.4g48gb` | 4g48gb |
  | 10 | `alibabacloud.com/ppu-8u.4g48gb` | 4g48gb |
  | 11 | `alibabacloud.com/ppu-16u.4g48gb` | 4g48gb |
  | 12 | `alibabacloud.com/ppu-24u.4g48gb` | 4g48gb |
  | 13 | `alibabacloud.com/ppu-32u.4g48gb` | 4g48gb |
  | 14 | `alibabacloud.com/ppu-64u.4g48gb` | 4g48gb |

  该清单是 §5 `devices.ppu.customresources` 的**默认预置值**（见 §6.8 决策 2）。

- **MIG 档位组合规律**（RUNE mig 文档）：算力份数与显存规格**分开切分**，
  合法组合共 14 种（2 + 3 + 9），与官方组件页资源清单逐一对应：

  | 显存规格 | 可选算力份数 |
  |---|---|
  | `1g12gb`（12GB） | `4u`、`8u` |
  | `2g24gb`（24GB） | `1u`、`12u`、`16u` |
  | `4g48gb`（48GB） | `1u`、`2u`、`3u`、`4u`、`8u`、`16u`、`24u`、`32u`、`64u` |

  "落在哪个档位由设备插件按卡的实际切分能力上报决定，以节点上的 Allocatable 为准"。
  MIG 语义是**隔离而非超卖**：切分实例的算力与显存之和不超过整卡总量，实例间互不
  牵连，但**没有卡间互联**（多卡并行/张量并行不可用，见 §6.2）。
  （v3.3 实测注：上表为 M890P 档位。**810E** 实测 GPU instance 档位为
  `4g48gb`（2 实例/卡，Profile 5）与 `8g96gb`（1 实例/卡，Profile 3），
  默认 compute instance 分别为 `28u.4g48gb`（Profile 9）与
  `64u.8g96gb`（Profile 18）——均不在官方 14 种清单内，已补入
  §6.8 决策 2 的 `customresources` 默认清单；且 v1.4.0 插件在 810E 上
  枚举 MIG 设备失败，无法上报，见 §7.4 上游限制。）
  MIG 概念分两层：GPU instance（对应 `ppu-*` 资源，本文档处理对象）与
  Compute instance（GPU instance 内再细分，独占 CU、复用其他资源；官方文档标注
  "多数情况下只与第一层打交道"，其资源名格式未知，见 §6.7）。
- MIG 管理 CLI：节点侧 `ppu-smi`（`-mig 1` 开启 MIG 模式，可查询/创建/删除实例），
  子命令随 SDK 版本变化。**切换 MIG 模式会重建设备配置，打断运行中的任务**。
  本设计不依赖该工具（静态消费 Allocatable），但它是 P3 阶段 HAMi 动态管理 MIG
  实例的潜在途径（见 §8）。

- 节点标签（灵骏节点池文档）：
  - `aliyun.accelerator/xpu_type=ppu`
  - `aliyun.accelerator/ppu_name`（如 `PPU-ZW810E`）
  - `aliyun.accelerator/ppu_count`（如 `16`）
  - `aliyun.accelerator/ppu_mem`（如 `98304MiB`）
- 节点污点：`node-role.alibabacloud.com/lingjun`（Pod 需容忍）。
- 官方建议在 kube-scheduler 上为 `alibabacloud.com/ppu` 开启 binpack（见 §6.3 注意点）。

### 2.2 关键结论

MIG 实例的**发现、上报、创建、挂载全部在阿里组件 + 驱动侧闭环**。K8s 视角下每个 MIG
规格是一个独立的 Extended Resource，Pod 按资源名 + 数量申请，kubelet 调用插件完成分配。
这与 NVIDIA MIG（HAMi 经 `nvidia-smi mig` 自管实例）根本不同，决定了本设计采用
"复用外部 device plugin"模式而非"自管设备"模式。

### 2.3 两层调度的官方分工（RUNE scheduling 文档）

官方表述："PPU 的调度有两层：**卡在节点内怎么选**，任务在**节点之间怎么放**。
前者由设备插件负责，后者由 kube-scheduler 配合拓扑信息决定。"

- 节点内选卡：勾选 `Enable PPU Topology` 后，设备插件按物理拓扑挑互联带宽最高的
  卡组合（申请粒度建议 1/2/4/8/16，机内 8 卡高速互联，跨机走 ICN Link）；
- **设备插件自动把跨机互联需要的 channel 设备与环境变量注入容器**——该动作发生在
  kubelet 分配阶段，与谁做调度决策无关，HAMi 接管后不受影响（对 §6.2 风险的关键缓解）；
- 节点间放置：官方建议为 `alibabacloud.com/ppu` 显式配置 kube-scheduler binpack
  权重（`binpackResourceWeight` 增加 resourceName；**只勾总开关不生效**）；
- 多机任务：ACK 另提供**超节点维度网络拓扑感知调度**（机架 → 交换域 → 超节点 →
  节点四层放置）与**成组调度**（gang scheduling：一组 Pod 要么都拿到资源要么都不
  启动；配套 `maxSplits`、`whenNotSatisfied: DoNotSchedule`）——HAMi 接管后这两项
  对 PPU Pod 的默认效力受影响，见 §6.6。

---

## 3. HAMi 源码观察

### 3.1 设备抽象

核心接口 `device.Devices`（`pkg/device/devices.go:34-60`），13 个方法。所有通用流程
通过 `device.GetDevices()`（即 `DevicesMap`）多态遍历，**新设备无需改动任何调度器核心**：

| 通用流程 | 调用位置 | 调用的后端方法 |
|---|---|---|
| 准入改写 | `pkg/scheduler/webhook.go:111-134` | `MutateAdmission`（任一命中 → `hasResource=true`） |
| schedulerName 注入 | `webhook.go:170-177` | 无（通用，改为 hami-scheduler） |
| 节点注册 | `pkg/scheduler/scheduler.go:1056 register()`，15s 周期 | `GetNodeDevices` / `CheckHealth` |
| 请求收集 | `devices.go:751 Resourcereqs` 遍历所有后端 | `GenerateResourceRequests` |
| 打分选卡 | filter 流程（scheduler.go:2008 calcScore） | `Fit` / `ScoreNode` |
| 注解回写 | `scheduler.go:2046-2052` | `PatchAnnotations` |
| 用量记账 | `scheduler.go:328 onAddPodLocked` | 解码 `SupportDevices` 注解（无方法调用） |

### 3.2 关键数据结构

- `ContainerDeviceRequest`（devices.go:234）：`Nums / Type / Memreq / Coresreq / ...`，
  **单 Type**——一个容器请求一种设备类型（本设计借此约束单容器单规格，见 §4.3）。
- `DeviceUsage`（devices.go:118）：调度器缓存中的每设备条目，`Count/Used` 支持时间片
  复用语义（`Count > 1` 即可共享）；`Type` 为规格标识。
- `ResourceNames`（devices.go:210）：单 `ResourceCountName`，用于
  `device.CheckHealth`（devices.go:687）、`validateRegisteredDevices`（config.go:397）、
  webhook `fitResourceQuota`（webhook.go:349，仅当 Memory/Core 名非空才走）。三处均可
  绕过或不触发（§4.4），故**无需修改接口**。

### 3.3 可参照的先例

| 先例 | 参照点 |
|---|---|
| `pkg/device/awsneuron/device.go:119-168` | **外部 device plugin 共存模式**：`GetNodeDevices` 直接扫 `node.Status.Capacity` 的 Extended Resource，无 HAMi 侧注册注解、无握手协议；`NodeCleanUp` 返回 nil。PPU 与此场景同构 |
| `pkg/device/vastai/device.go` | 最小骨架（404 行）：常量、注册、`Fit` 的数量守恒、`PatchAnnotations` 标准写法 |
| `pkg/device/iluvatar/device.go:61-82` | 多实例模式（一芯片一后端实例）。**本设计不采用**：15 个规格 × 15 份配置/注解 key 过重 |
| `pkg/scheduler/config/config.go:132-148, 184-309, 346-362` | 设备注册接线：`Config` 字段 + `deviceInitializers` 一项 + `anyDeviceConfigured` 一条 |

### 3.4 记账口径（重要约束）

`onAddPod`（scheduler.go:305-325）只恢复带 `hami.io/vgpu-node` 注解
（`util.AssignedNodeAnnotations`，types.go:21，由 scheduler.go:2047 在 filter 成功后
写入）的 Pod。
绕过 HAMi webhook 的 Pod（显式指定其他 schedulerName）不进入 HAMi 节点用量，会造成
超卖。webhook 对请求了 PPU 资源的 Pod 强制注入 hami-scheduler，正常路径全覆盖；
awsneuron 模式下该风险等同存在，本设计接受并记录（§6.1）。

---

## 4. 设计方案

### 4.1 总体架构与职责边界

```
用户 Pod: resources.limits: { alibabacloud.com/ppu-1u.2g24gb: 1 }
   │
   ▼
HAMi Webhook
   MutateAdmission: limits 匹配 ppu* 资源名 → true
   → 注入 schedulerName=hami-scheduler（limits 原样保留，不删除）
   │
   ▼
kube-scheduler（extender 模式）
   内置 NodeResourcesFit 按 extended resource 数量过滤节点（第一重校验）
   │
   ▼
HAMi extender /filter
   register 阶段缓存的节点 PPU 清单（来自 Status.Allocatable）
   → Fit：按规格匹配 + 剩余实例数守恒 → 选定唯一节点
   → PatchAnnotations 写 hami.io/ppu-devices-{to-allocate,allocated}
   │
   ▼
HAMi extender /bind → 绑定节点
   │
   ▼
kubelet → ack-ppu-device-plugin：按 limits 数量分配具体 MIG 实例/整卡并挂载
```

HAMi 记录的设备 UUID 是**记账用虚拟 ID**（`<node>-<spec>-<index>`），对运行时无约束力；
实例级选择归 kubelet + 阿里插件。两套记账（kube-scheduler 与 HAMi）均以 Pod limits 的
真实值为源，口径一致。

该分工与官方两层调度表述（§2.3）对齐：HAMi 只替换"节点之间怎么放"这一层，"节点内
怎么选"（拓扑最优组合、互联 channel 注入）完整保留给阿里设备插件。

### 4.2 配置与注册

`PPUConfig`（新文件内定义）：

```yaml
ppu:
  resourceCountName: "alibabacloud.com/ppu"      # 整卡资源名（主资源）
  migResourcePrefix: "alibabacloud.com/ppu-"     # MIG 规格前缀
```

```go
type PPUConfig struct {
    ResourceCountName string `yaml:"resourceCountName"`
    MIGResourcePrefix string `yaml:"migResourcePrefix"`
}
```

`InitPPUDevice(config PPUConfig) (device.Devices, error)`：

- 常量：`PPUCommonWord = "PPU"`；注解 key **硬编码小写**：
  `hami.io/ppu-devices-to-allocate` / `hami.io/ppu-devices-allocated`
  （注册进 `device.InRequestDevices` / `device.SupportDevices`）。
  key 与 CommonWord **解耦**，不走 vastai:62-64 的
  `Sprintf("hami.io/%s-devices-*", commonWord)`（那会生成大写 `PPU` 的 key），
  先例为 awsneuron:70（`CommonWord="AWSNeuron"`，key 硬编码
  `hami.io/aws-neuron-devices-allocated`）
- **不注册** `util.HandshakeAnnos`（无 HAMi 侧握手协议），`NodeCleanUp` 返回 nil
- 前缀校验：`MIGResourcePrefix` 必须以 `ResourceCountName + "-"` 开头，配置错误时
  **返回 error**——因此签名必须双返回值，匹配 `deviceInitializers` 的
  `initFunc func(any) (device.Devices, error)`（config.go:184-189），错误进入
  `initErrors` 后调度器拒绝启动该后端

### 4.3 资源识别

匹配规则（单容器内）：

- 整卡：`limits[alibabacloud.com/ppu]`（缺失时回看 `requests`，同 vastai:132-135）
- MIG：遍历 `limits`，资源名以 `alibabacloud.com/ppu-` 开头且匹配
  `^ppu-\d+u\.\d+g\d+gb$` 后缀
- 合法值：正整数；显式 `0` 视为"不请求"（对齐 vastai:137-142 的
  `GenerateResourceRequests` 语义与 nvidia 注释约定）
- **一个容器只允许请求一种 PPU 规格**：匹配到多个不同规格时返回
  `device.ErrInvalidDeviceRequest` 拒绝（`ContainerDeviceRequest` 单 Type 限制；
  明确失败优于静默丢弃）。同一规格出现在 limits 与 requests 以 limits 为准。
- **一个 Pod 的所有容器必须请求同一规格**（v3.2 新增）：`Fit` 的规格标识
  从 Pod 容器推导（§4.4a），无法按容器区分规格。`MutateAdmission` 在
  admission 阶段校验并拒绝多规格 Pod（fail-closed）；漏网 Pod 在 `Fit`
  推导冲突时同样失败（双保险，表现为 Pending）。显式 `0` 的容器视为
  不请求，不参与一致性比较。

**实现约束——单一匹配函数**：资源识别必须收敛为一个函数
`matchPPUResource(name) (spec string, isMIG bool, ok bool)`，
`MutateAdmission` / `GenerateResourceRequests` / `GetNodeDevices` / `CheckHealth`
四处全部复用，禁止各自实现。理由：识别口径分裂会导致"webhook 判定为设备 Pod 而
请求收集解析不出规格"的中间态（Pod 进入 hami-scheduler 但记账缺失，见 §6.7）。

### 4.4 各接口实现要点

| 方法 | 实现 |
|---|---|
| `CommonWord()` | `"PPU"` |
| `MutateAdmission(ctr, pod)` | 按 §4.3 匹配 → true；值非法（负数/非整数）返回 error 由 webhook 拒绝；Pod 级规格一致性校验（§4.3 v3.2，失败拒绝） |
| `GenerateResourceRequests(ctr)` | 按 §4.3 解析 → `{Nums: n, Type: PPUDevice（"PPU"）}`（v3.2：request.Type 必须 = CommonWord，见 §4.4a；规格由 `Fit` 从 Pod 推导）；未匹配返回零值 |
| `GetNodeDevices(n)` | 扫 `n.Status.Allocatable` 中全部 ppu/规格资源：每 `i` 个实例生成一条 `DeviceInfo{ID: "<node>-<spec>-<i>", Index: i, Count: 1, Devmem: 从规格名解析的 MiB（整卡读 `aliyun.accelerator/ppu_mem` 标签，解析失败置 0）, Type: 规格标识, Health: true, DeviceVendor: "PPU"}`。无任何 PPU 资源 → 返回空列表 + error（该节点无 PPU，调度器跳过，模式同 awsneuron:123-125） |
| `CheckHealth(devType, n)` | 自实现（不用 `device.CheckHealth`，devices.go:687——它只检查单一 `ResourceCountName`，PPU 需对全部 ppu* 资源求和）：所有 ppu* 资源 allocatable 之和 ≤ 0 → `(false, false)` 触发清理；否则以"资源名:数量"拼接的**容量指纹**判断 needUpdate（可直接复用 `device.AllocatableHealth`，devices.go:703——把 ppu* 资源总和作 allocatable、指纹字符串作 anno 传入），指纹变化（驱动重切 MIG）即触发 re-register |
| `Fit(devices, req, pod, nodeInfo, allocated)` | 规格按 §4.4a 从 Pod 推导；过滤 `Type == 推导规格` 且 `Health` 且 `Used == 0`（Count=1 独占）的实例，取 `Nums` 个；不足返回 false + 原因（复用 `common.CardTimeSlicingExhausted` 等原因码）。支持 `CheckUUID` 过滤（`hami.io/use-ppu-uuid` / `nouse-ppu-uuid`）。**不实现** time-slicing 与 mutex 分支之外的特殊拓扑（拓扑感知见 §6.2） |
| `ScoreNode(...)` | 返回 0（沿用 HAMi 通用节点打分，node 维度 binpack/spread 由调度器参数控制） |
| `AddResourceUsage(pod, n, ctr)` | `n.Used++`（标准） |
| `PatchAnnotations(pod, annoinput, pd)` | 标准写法：`EncodePodSingleDevice` 写入 `InRequestDevices`/`SupportDevices` 两个 key。**不写任何 vendor 特定注解**（阿里插件不消费 HAMi 注解，区别于 awsneuron 写 `AWS_NEURON_IDS`） |
| `LockNode / ReleaseNodeLock` | `nodelock.LockNode/ReleaseNode` + 通用 `NodeLockKey`（同 vastai:100-112，防 filter/bind 竞态） |
| `NodeCleanUp(nn)` | 返回 nil |
| `GetResourceNames()` | `{ResourceCountName: 配置的主资源名}`（Memory/Core 名为空 → webhook `fitResourceQuota` 自动跳过；`validateRegisteredDevices` 以主资源名参与冲突检测） |

**规格标识（Type）编码**：`"ppu"`（整卡）或 `"ppu-1u.2g24gb"`（MIG，资源名去掉
`alibabacloud.com/` 前缀）。存入注解 `UUID,Type,mem,cores` 的 Type 字段，解码后可
完整还原规格。

**Type 的两套语义（v3.2 定案）**：

| 字段 | 取值 | 消费方 |
|---|---|---|
| `ContainerDeviceRequest.Type`、`PodDevices` 的 key | `"PPU"`（CommonWord） | `score.go:104`（按它查 DevicesMap 解析后端）、`node_policy.go:120-121`（OverrideScore 按它查 DevicesMap）、`fitInDevices:150`（按它写 PodDevices） |
| `ContainerDevice.Type`（注解 Type 段）、`DeviceInfo.Type`、`DeviceUsage.Type` | 规格标识（`"ppu"` / `"ppu-1u.2g24gb"`） | `Fit` 规格精确匹配、注解记账还原、监控展示 |

### 4.4a request.Type 的源码约束与规格推导（v3.2 新增）

调度框架对 `request.Type` 有两处硬性要求，v3.1 方案（request.Type = 规格标识）
会在此失败：

1. `score.go:104`：`devPlugin, ok := device.GetDevices()[k.Type]` —— request.Type
   必须是 `DevicesMap` 的 key（= 各后端 `CommonWord()`）；
2. `node_policy.go:120-121`：`OverrideScore` 遍历 `PodDevices`，按其 key 查
   `DevicesMap` —— PodDevices 的 key（= `fitInDevices:150` 写入的
   `devinput[k.Type]`）同样必须是 CommonWord。

因此 `GenerateResourceRequests` 返回 `Type: "PPU"`，**规格信息在 `Fit` 内从 Pod
容器资源重新推导**（`requestSpec`）：

- 推导优先级：① request.Type 本身就是规格标识（直接调用 `Fit` 的测试/未来
  调用方）→ 直接采用；② 扫 Pod 的 init/regular 容器，取第一个带正数 PPU
  请求的容器的规格（admission 已保证全 Pod 同规格，见 §4.3）；
- 推导失败（Pod 无 PPU 请求）→ 无设备匹配 → fail-closed（Pending）；
- 该方案的代价是 **Pod 级单规格约束**（§4.3 v3.2 新增），由 `MutateAdmission`
  在 admission 阶段强制。

### 4.5 调度语义

- **独占粒度**：所有 PPU 设备（整卡与 MIG 实例）`Count=1, Used∈{0,1}`，无共享。
  与阿里 MIG 实例独占语义一致。
- **守恒保证**：三重防线——① HAMi `Fit` 按自己记账判满；② kube-scheduler
  NodeResourcesFit 按 extended resource 判满（extender 之前，生效条件：PPU 条目
  在 extender `managedResources` 中注册且 `ignoredByScheduler: false`，见 §6.8
  ——HAMi 现有设备条目全部为 true，该防线对它们不生效，PPU 有意选择不同）；
  ③ kubelet 分配时数量硬约束。①②拒绝 → Pod pending；③拒绝发生在**绑定之后**，
  表现为 CreateContainerError 反复重启而非 Pending，故 ①② 是主要防线。
- **节点选择**：HAMi filter 返回单节点（既有行为），node 维度 binpack 由 HAMi
  `NodeSchedulerPolicy` 控制。

### 4.6 Pod 注解示例

```json
{
  "hami.io/ppu-devices-allocated": "node1-ppu-1u.2g24gb-0,ppu-1u.2g24gb,0,0:;",
  "hami.io/ppu-devices-to-allocate": "node1-ppu-1u.2g24gb-0,ppu-1u.2g24gb,0,0:;",
  "hami.io/vgpu-node": "node1"
}
```

（格式为既有 `EncodeContainerDevices` 四段式：`UUID,Type,Usedmem,Usedcores`，
`;` 分隔容器。）

---

## 5. 仓库改动清单

**新增**（已完成）

| 文件 | 内容 | 状态 |
|---|---|---|
| `pkg/device/ppu/device.go` | 上述接口实现 | 已完成（v3.2 方案） |
| `pkg/device/ppu/device_test.go` | 单元测试（见 §7） | 已完成（§7.1 全部用例） |

**修改（注册式追加，无核心调度逻辑变更）**（已完成）

| 文件 | 改动 | 状态 |
|---|---|---|
| `pkg/scheduler/config/config.go` | ① `Config` 加 `PPUConfig ppu.PPUConfig \`yaml:"ppu"\``；② `deviceInitializers` 追加 ppu 项（initFunc 直接透传 `InitPPUDevice` 的双返回值）；③ `anyDeviceConfigured` 追加条件 | 已完成 |
| `charts/hami/values.yaml` | `devices.ppu`：`resourceCountName` / `migResourcePrefix`（默认启用结构，与 awsneuron 等一致）+ **`enabled: true` 与 `customresources`（默认预置 §2.1 官方 14 种 MIG 规格清单，官方未公布的新规格由管理员增改，vastai/biren/tecorigin 同模式，见 §6.8）** | 已完成 |
| `charts/hami/templates/scheduler/device-configmap.yaml` | 渲染 ppu 配置块 | 已完成 |
| `charts/hami/templates/_helpers.tpl` | `hami-vgpu.scheduler.managedResources` 追加 ppu 块：整卡 + `customresources` 逐项注册，**`ignoredByScheduler: false`**（决策理由见 §6.8） | 已完成 |

**不改动**：`devices.go` 接口、webhook、scheduler 核心、其他设备包、HAMi 侧
device plugin（不需要）。

---

## 6. 边界情况与风险

### 6.1 非 HAMi Pod 的记账缺口

绕过 webhook 的 Pod（显式指定其他 schedulerName）不进入 HAMi 记账（§3.4），
可能被 HAMi 超卖后挤占。缓解：① webhook 常态全覆盖；② kube-scheduler
NodeResourcesFit 那一重仍会拒绝真正的数量超卖（HAMi 记账缺口不影响该防线）；
③ 文档化运维约束。接受该风险（与 awsneuron 一致）。

### 6.2 拓扑感知降级

阿里"Enable PPU Topology"的**节点内最优卡组合选择**在 HAMi 接管后对 PPU Pod 部分失效：
HAMi 选节点、kubelet 触发设备插件选卡，设备插件的拓扑选卡逻辑本身仍然执行（它不感知
调度器是谁），但 HAMi 的节点选择不掌握机内拓扑，可能出现"节点有卡但组合非最优"。
多卡（2/4/8/16）任务对机内互联敏感时建议：不设 `schedulerName: hami-scheduler`
走原生链路，或依赖节点池内同构性 + HAMi binpack。

**不受影响的部分**（RUNE scheduling 文档确认）：跨机互联所需 channel 设备与环境
变量由设备插件在 kubelet 分配阶段注入，与调度决策方无关，HAMi 接管后照常生效。

**MIG 实例天然无卡间互联**（隔离切分，官方明确张量并行跑不起来），因此 MIG Pod
不受本条影响；受影响的是**整卡多卡**任务。

### 6.3 与阿里官方 binpack 建议的关系

灵骏文档建议为 `alibabacloud.com/ppu` 配置 kube-scheduler binpack 权重
（`binpackResourceWeight` 必须显式添加该 resourceName，仅勾总开关不生效——RUNE
install/scheduling 文档均强调）。HAMi filter 返回单节点后，kube-scheduler 的
score 阶段对 PPU Pod 不再产生区分作用；碎片整理由 HAMi 的
`NodeSchedulerPolicy=binpack` 接管。**安装说明中提示二者只需其一生效，不冲突**。
另注意官方对 binpack 的权衡提示（故障影响面集中、散热压力），HAMi 侧按业务分级
配置节点策略即可。

### 6.4 MIG 容量动态变化

驱动重切 MIG → Allocatable 规格集合变化 → 容量指纹触发 re-register（15s 内）。
原规格消失时，重建 Pod 调度失败（行为正确）。

**"已运行 Pod 不受影响"仅在重切只新增切分、不动已有实例时成立**。删除在用
实例的切分会使容器内设备句柄失效（RUNE 原文确认：切换 MIG 模式重建设备配置、
节点上正在使用 PPU 的容器会受影响）。HAMi 侧另有**记账连续性**问题：虚拟 UUID
`<node>-<spec>-<index>` 绑定规格集合，规格集合变化后 re-register 生成全新实例
清单，在跑 Pod 注解中的旧虚拟 UUID 不在新清单中，其用量无法恢复映射 →
记账丢失 → 超卖窗口。

**运维约束（安装文档必须写明）**：重切节点先 cordon（摘出调度），等在跑 PPU
Pod 退出或迁移后再操作；重切后重建受影响 Pod。切换 MIG 模式（`ppu-smi -mig`）
同属运维侧前置约束，与 HAMi 无关但应在安装文档中提示。

### 6.5 显存数据仅记账用途

规格名解析的显存 / `ppu_mem` 标签仅用于监控展示与 `DeviceInfo.Devmem` 记账，
不参与调度决策（HAMi 不做 PPU 显存切分）。

### 6.6 成组调度与超节点拓扑调度失效（新增）

HAMi 接管 PPU Pod 调度后，ACK 面向 PPU 的两项调度增强默认不再作用于这些 Pod：

- **成组调度（gang scheduling）**：多机训练的成组保障由 HAMi 侧机制（PodGroup/
  抢占预留）承接，行为与阿里原生实现不一致；官方描述的"前几个 Worker 起来占着卡
  等后面"的防饿死场景需在 HAMi 侧验证。
- **超节点四层网络拓扑调度**（机架 → 交换域 → 超节点 → 节点）：HAMi 自身有
  对应能力的雏形——`--topology-tier-labels`（多级节点标签拓扑）与 superpod 体系
  （`hami.io/superpodid`、`NodeSchedulerPolicySuperpod`，见 scheduler.go 的
  `injectSuperpodAffinity`）。**理论上把阿里的超节点层级标签映射为 HAMi 的
  topology-tier-labels 即可部分承接**，但未验证标签可得性，列入 P3（§8）。

多机多卡强耦合训练任务在 P2 阶段建议继续走原生调度器（不设 hami-scheduler）。

### 6.7 未识别 ppu-* 资源的行为（新增）

若阿里未来上报超出当前正则的规格（如 Compute instance 层资源、新显存格式），
行为由 §4.3 的单一匹配函数统一决定：

- `MutateAdmission` 不识别 → Pod 不被视为 PPU Pod → 保留原 schedulerName 走
  原生链路，**安全降级**（不接管、不超卖，代价是脱离 HAMi 管理）；
- 已识别规格的解析异常（值非法）→ webhook 拒绝，fail-closed。

由于 `GetNodeDevices` 与请求侧共用匹配函数，两侧识别集合一致，不会出现
"记账包含某规格而请求侧不认识"的分裂。上线后应在调度器日志中对
"以 `migResourcePrefix` 开头但格式未识别"的资源名输出 warning，作为新规格的
预警信号（开放问题 #6）。

### 6.8 extender managedResources：不注册则完全脱管（关键，评审补充）

HAMi 默认部署**自带 kube-scheduler**（`templates/scheduler/configmap.yaml`），
Pod 进入 hami-scheduler 后，是否调用 HAMi extender 由该 kube-scheduler 配置中
extender 的 `managedResources` 决定（`_helpers.tpl` 的
`hami-vgpu.scheduler.managedResources`；**精确匹配资源名，不支持前缀/通配**；
Pod 请求列表中任一资源才触发 extender 的 filter/bind）。

PPU 的整卡与全部 MIG 规格资源名**必须逐个注册进 managedResources**。漏配某规格
时：webhook 仍会注入 `schedulerName=hami-scheduler`（`MutateAdmission` 与
extender 配置无关），但 kube-scheduler 不调用 extender → 该 Pod 走默认调度路径
（NodeResourcesFit + DefaultBinder）→ **不会超卖**（NodeResourcesFit 对 extended
resource 的"已分配 requests 之和 ≤ Allocatable"记账是准确的），但 HAMi 不记账、
不写注解、不参与 quota 与 binpack → **完全脱离 HAMi 管理**：监控/记账/配额/
调度原因码全部盲区，管理面一致性被破坏。**漏配任何一个在用规格都落入该路径。**

三个设计决策：

1. **`ignoredByScheduler: false`**（与 HAMi 现有设备全部为 true 不同）。现有
   设备用 true 是因为显存/算力按 MiB、百分比切分，NodeResourcesFit 的"requests
   之和 ≤ Allocatable"语义会误杀合法共享。PPU 是纯整数实例计数、无切分、一 Pod
   独占一份，两侧记账口径完全同构，置 false 无副作用且：① 使 §4.5 防线②生效；
   ② 缓解 §6.1——非 HAMi Pod（原生调度器）的占用被 HAMi 侧的 NodeResourcesFit
   看见，超卖表现为 Pending 而非绑定后 CreateContainerError。若沿用 true：HAMi
   Pod 的 NodeResourcesFit 跳过 ppu 资源，非 HAMi Pod 的占用不可见，撞车推迟到
   kubelet 层才暴露。
2. **MIG 规格清单静态化**：managedResources 是 kube-scheduler 启动配置，而 MIG
   规格集合动态可变（§2.1）。方案：values.yaml `devices.ppu.customresources`
   **默认预置阿里云官方组件文档公布的全部 14 种 MIG 规格**（§2.1 清单，
   v1.4.0/M890P）**加 PPU-ZW810E 实测默认切分 2 种**（`28u.4g48gb`、
   `64u.8g96gb`，§7.4 实测：插件升级支持 810E MIG 枚举后零改动接管；
   档内更细的 compute 切分未实测，届时按实际 Allocatable 追加；
   chart 升级时随官方清单演进），非标切分或阿里新增规格时由
   集群管理员增改并滚动重启 hami-scheduler（vastai/biren/tecorigin 同模式）。
   默认全量预置把漏配风险压缩到"官方未公布的新规格"一种情形，与决策 3 的
   漏配预警形成双保险。
3. **漏配预警**：webhook 与 scheduler 同进程、共享设备配置，
   `MutateAdmission` 命中 ppu 资源但资源名不在已注册 managedResources 清单
   （整卡 + `customresources`）时输出脱管 warning，与 §6.7 的格式告警互补，
   纳入 §7.2 验收第 11 项。

外部 kube-scheduler 部署模式（用户自带调度器 + extender）：由用户自行在其
调度器配置中注册同样的 managedResources，安装文档提示。

---

## 7. 测试计划

### 7.1 单元测试（`pkg/device/ppu/device_test.go`）

- 规格解析三组预期：
  ① 整卡 + 全部 14 种 MIG 规格 → 正确解析出 Type；
  ② 显式 `0` → 零值请求 + nil（"不请求"，vastai:137-142 语义）；未识别格式
  （`ppu-1u`、`ppu-x`、Compute instance 层资源名）→ 不匹配 + nil
  （安全降级，§6.7）；
  ③ 已识别规格的非法值（非整数 quantity 如 `0.5`、超 int64 的 `16Ei`=2^64）
  → `ErrInvalidDeviceRequest`（注：`1Ei`=2^60 可被 int64 表示，不触发；
  负数/小数会被 apiserver 的 Quantity 校验先拦，单测仅保留防御性覆盖）
- 混合规格请求拒绝（limits 同时含两种 ppu-* 资源 → `ErrInvalidDeviceRequest`）
- `GetNodeDevices`：构造带多种 ppu* Allocatable 的 Node → 实例条目数、Type、虚拟 UUID、Devmem；空节点 → error；`ppu_mem` 标签缺失 → Devmem=0 不报错
- `CheckHealth`：全零 → (false,false)；指纹变化 → (true,true)；指纹不变 → (true,false)
- `Fit`：规格匹配、数量守恒（剩余不足返回 false + 原因码）、use/nouse-uuid 过滤、不健康实例跳过
- `PatchAnnotations` 写入 + `DecodePodDevices` 往返一致
- `InitPPUDevice`：前缀校验失败返回 error；重复 init 幂等（`InRequestDevices` 已存在判断，模式同 vastai:60-65）

### 7.2 真机验收清单（ACK 灵骏节点池）

（v3.3：下列 11 项中，第 2/3/5(识别段)/6/7 项已在 PPU-ZW810E 实机验证通过，
第 1/4/8/9/10/11 项与 MIG Pod 全链路（第 5 项）依赖 ACK 灵骏环境或 M890P，
实测记录与结论见 §7.4。）

1. 安装 `ack-ppu-device-plugin`（勾选 Enable PPU Topology）+ HAMi（ppu 配置启用）；
   按 RUNE install 文档顺序先验证 `Allocatable` 出现 `alibabacloud.com/ppu` 与
   `ppu-*u.*g*gb` 系列
2. 确认调度器日志：节点注册出现 PPU 设备清单，`hami.io` 无握手告警
3. 部署整卡 Pod（`alibabacloud.com/ppu: 1` + lingjun toleration，RUNE 文档冒烟
   样例）→ Running、注解正确、`Allocated resources` 显示分配
4. 部署带 `nodeSelector: aliyun.accelerator/xpu_type: ppu` 的整卡 Pod（平台侧
   接入形态，见 RUNE scheduling 文档）→ 调度正确
5. 部署 MIG Pod（官方档位表内规格，如 `alibabacloud.com/ppu-4u.4g48gb: 1`）→ 同上
6. 超卖测试：请求数 > 节点容量 → Pending，事件给出 HAMi 原因码
7. 驱动重切 MIG（`ppu-smi`，在摘出调度的节点上操作）→ 15s 内 re-register，
   新规格可调度，原规格 Pod 重建失败原因正确
8. 多卡整卡任务（如 `ppu: 8`）验证容器内互联 channel 设备与环境变量注入正常
   （HAMi 接管不影响注入的实证，§6.2）
9. HAMi webhook 停机窗口创建 PPU Pod（指定 default-scheduler）→ 验证 §6.1 行为边界
10. 未识别规格降级演练：手工向节点 patch 一个 `alibabacloud.com/ppu-test.9g99gb`
    类资源（或配置宽松前缀）→ Pod 走原生调度器 + 调度器日志出现 warning（§6.7）
11. managedResources 完备性演练（§6.8）：从 `customresources` 删除一个在用
    MIG 规格（模拟"阿里新增规格、chart 默认清单未跟上"）→ 请求该规格的 Pod 被
    DefaultBinder 绑定但 HAMi 无记账，webhook 出现脱管 warning；补回
    `customresources` + 滚动重启 hami-scheduler 后恢复接管

### 7.3 回归

`go test ./pkg/device/ppu/... ./pkg/scheduler/...`；重点确认
`Test_InitDevicesWithConfig_*`（config_test.go）对新增配置块的兼容。
chart 渲染：`charts/hami/tests/breaking_change_fields_test.yaml` 已补
`devices.ppu.customresources` / `ignoredByScheduler: false` / device-configmap
`ppu` 配置块渲染用例（vastai/biren 用例模式 + PPU 特有的
`ignoredByScheduler: false` 相邻断言）。

### 7.4 真机验收记录（v3.3，PPU-ZW810E，2026-12-10）

**环境**：单节点 kubeadm（v1.28.15）+ containerd 1.6.32；Alibaba Cloud
Linux 3（内核 5.10.134）；256 核 / 1.5TiB；**PPU-ZW810E × 16**
（98304MiB/卡；驱动 2.1.1-rbd225061717；ppu-smi v1.22 / HGGC 13.0）；
ack-ppu-device-plugin **v1.4.0**（`--enable-topology`）；HAMi 本 commit
构建（hami-scheduler 镜像 `hami-scheduler:ppu-test`，源码含本修复）。
节点无灵骏标签（`aliyun.accelerator/ppu_mem` 缺失 → `Devmem=0` 仅记账，
不影响调度，符合 §4.4/§6.5）。

**实测结果**（编号对应 §7.2 清单）：

| # | 场景 | 结果 | 关键证据 |
|---|---|---|---|
| 2' | 节点注册 | 通过 | `Registered ppu device` × 16，虚拟 UUID `<node>-ppu-0..15`，无握手告警 |
| 3' | 整卡单卡 `ppu:1` | 通过 | Running；注解 `hami.io/ppu-devices-allocated="<node>-ppu-15,ppu,0,0:;"`；容器挂载实际设备（虚拟 UUID 仅记账，实例归 kubelet，§4.1 实证） |
| 3'' | 整卡多卡 `ppu:2` | 通过 | 注解含 2 实例（`-ppu-14`、`-ppu-13`）；容器挂载 2 设备 + 控制设备 |
| 5' | MIG 规格识别（`ppu-28u.4g48gb`，810E 实测切分规格，节点无该资源） | 通过 | 日志 `Detected ppu device request spec="ppu-28u.4g48gb"`（device.go 识别路径实测）；Pending + 原因码 `1 Insufficient alibabacloud.com/ppu-28u.4g48gb`，无误调度不崩溃（§6.7 降级正确） |
| 6' | 超卖 `ppu:16`（已占 3） | 通过 | Pending + 原因码 `1 Insufficient alibabacloud.com/ppu` |
| 7' | 节点摘除自愈（删除/重启 device plugin，Allocatable 16→0→16） | 通过 | 节点移出调度器注册表（`node unregistered`）→ 下一个 15s register 周期 re-register → 期间 Pending 的 Pod 自动恢复调度成功（§6.4 指纹变化触发 re-register 实证） |

**发现的缺陷（本 commit 修复）**：`device.go:168` `klog.WarningS` 首参
按签名须为 error，原码误传 string → **编译失败**。改为 `klog.Warningf`。
该代码路径为 §6.7 的"`migResourcePrefix` 前缀命中但规格格式未识别"告警
分支。

**上游限制（非本后端缺陷，810E 补验条件）**：

- 驱动层 MIG 能力正常：`ppu-smi -mig 1 -i 0` 可启用 MIG 模式，
  `mig -cgi 5,5 -C` 成功创建 2×`MIG 4g48gb` GPU instance（各含 1 个
  `MIG 28u.4g48gb` compute instance），删除/关闭正常；
- 插件层枚举失败：v1.4.0（为 **M890P** 发布，2026-08）在 810E 上报
  `error getting mig device name handle: Not Found`，MIG Extended
  Resource 不上报（节点 Allocatable 仅 `alibabacloud.com/ppu: 16`）；
  registry 无更新版本 tag 可试；
- 故 810E 上 **MIG Pod 端到端调度不可验证**（HAMi 侧识别与降级行为已由
  5' 单独验证正确）；全链路需 M890P 环境或插件升级后补验；
- **810E 的 MIG 档位与 §2.1 官方清单（M890P）不同**：实测默认 compute
  instance 规格 `28u.4g48gb`（4g48gb GPU instance，Profile 9）与
  `64u.8g96gb`（8g96gb GPU instance，Profile 18）均不在预置 14 种清单
  中——该预警场景（§6.8 决策 2）首次实测成真。**已补入
  `devices.ppu.customresources` 默认清单**：后续插件版本支持 810E MIG
  上报后零改动接管；档内更细 compute 切分未实测，届时按实际
  Allocatable 追加。

**调优实测（运维建议）**：节点锁无外部释放方（awsneuron 同模式），
同节点 PPU Pod 串行间隔 = `HAMI_NODELOCK_EXPIRE`（chart
`scheduler.nodeLockExpire`，默认 5m，bind 后持锁至超时）。实测：默认
5m 时第二个 Pod 等待 5 分钟才获锁；调 30s 后背靠背两 Pod 调度间隔 33s，
单 Pod 秒级调度不受影响。生产环境应按吞吐需求显式调小（如 30s），并
知会：锁期间该节点对全部后端串行（与设备类型无关）。

**未覆盖项**（依赖 ACK 灵骏环境 / M890P / 多节点）：§7.2 第 1 项
（ACK 组件安装形态）、第 4 项（`xpu_type` nodeSelector 接入）、第 8 项
（多卡互联 channel 注入）、第 9/10/11 项（webhook 停机窗口、未识别规格
降级演练、managedResources 完备性演练）。第 5 项 MIG Pod 全链路已由
§7.4a 自研插件在 810E 打通（M890P 原生 ack-ppu-device-plugin 路径
仍待验）。

### 7.4a 自研 MIG 上报插件（v3.4，810E 端到端打通）

**动机**：§7.4 上游限制——ack-ppu-device-plugin v1.4.0 在 810E 枚举
MIG 失败（HGML 的 MIG device 层 API 缺失），但驱动层（ppu-smi 走
GI/CI 层 API）完整可用。逆向分析插件二进制确认失败 API 为
`deviceGetMigDeviceHandleByIndex`（M890P 有 MIG device 层，810E 无）。

**组件**：`cmd/hami-ppu-device-plugin`（约 400 行 Go，复用主 module 的
`k8s.io/kubelet` 依赖）：

- **枚举**：周期（默认 30s）子进程 `ppu-smi mig -lci` 解析全卡
  compute instances（表格按 2+ 空格切列，实测 fixture 单测覆盖）；
  失败保留上次清单（防抖动）；
- **上报**：每规格一个 gRPC server/socket，资源名
  `alibabacloud.com/ppu-<spec>`，如 2×`28u.4g48gb` →
  `alibabacloud.com/ppu-28u.4g48gb: 2`；新规格动态起 server 注册；
- **Allocate**：返回整卡设备节点挂载（`/dev/alixpu_ppu<N>` +
  `/dev/alixpu` + `/dev/alixpu_ctl`）+ env
  `PPU_MIG_VISIBLE_DEVICES=<ppu>:<gi>:<ci>`；
- **部署**：v2.11.0-ppu.2 起为 DS Pod 模式（`hami-ppu-device-plugin`
  镜像 + `examples/ppu/ppu-device-plugin-ds.yaml`，见 DEPLOY.md §2.4 /
  NODE-ADD.md §C.3/C.14）；早期 810E 以 systemd 守护
  （`ppu-mig-device-plugin.service`，仅历史参考）。旧版曾与
  ack-ppu-device-plugin 并存（分管 MIG 与整卡）；v2.11.0-ppu.2 为
  接管模式，已替代官方插件。

**实测**（810E，卡 0 MIG enabled，2×`28u.4g48gb`）：

| 路径 | 结果 | 关键证据 |
|---|---|---|
| 资源上报 | 通过 | 节点 Allocatable `alibabacloud.com/ppu-28u.4g48gb: 2`，与 `ppu: 16` 并存 |
| default-scheduler 直调 | 通过 | MIG Pod 10s Running；容器 env `PPU_MIG_VISIBLE_DEVICES=0:0:0` + 3 设备节点 |
| HAMi 完整链路 | 通过 | `hami.io/ppu-devices-allocated="<node>-ppu-28u.4g48gb-1,ppu-28u.4g48gb,0,0"`；hami-scheduler `Successfully bound`；容器注入同上 |

**关键发现**：HAMi 的 MIG 路径**不 patch pod 的 volumeMounts**（与
整卡路径不同——整卡由 HAMi patch hostPath 挂载），MIG Pod 的容器
设备挂载**完全依赖 device plugin 的 Allocate 响应**。自研插件的
mounts/env 即 MIG 容器注入的唯一来源，责任边界清晰。

**遗留风险**（v3.5 状态更新）：

1. ~~**整卡/MIG 混布冲突**~~ **已解决（v3.5 接管模式）**：
   插件 v2 `--report-whole-cards` 同时上报整卡 + MIG，MIG 已切卡
   （卡 0）从整卡清单剔除；实测整卡 Pod 分到卡 14、MIG Pod 分到
   卡 0，并存无冲突。ack-ppu-device-plugin DS 停用（v1.4.0 在
   810E 只报整卡 16 张含 MIG 卡的缺陷被绕过）；
2. **env 约定未验证（部分缓解）**：v3.5 升级为双保险注入——
   `CUDA_VISIBLE_DEVICES=MIG-<uuid>`（`ppu-smi -L` 实测给出
   `MIG-<uuid>` 格式实例 UUID，与 NVIDIA MIG 惯例完全对齐，PPU
   为 NVML/CUDA 兼容架构，该变量被计算运行时识别的概率最大）+
   `PPU_MIG_VISIBLE_DEVICES=<ppu>:<gi>:<ci>`。本机为纯调度验证机
   （`/root` 下 `compiler/container/pccl/pg1` 安装目录全空，无
   libcuda/libblaze 计算栈），容器内绑定机制**无法本机验证**——
   待灵骏集群（带计算运行时）补验；
3. **分配粒度（维持，架构限制）**：K8s device plugin 协议无"外部
   指定 device ID"通道；HAMi MIG 记账只记数量（注解
   `-ppu-28u.4g48gb-1`，与 NVIDIA MIG 模式一致）。两层独立选择
   无对齐锚点，根治需 HAMi 记 device 级分配（架构级改动，破坏与
   NVIDIA 模式一致性，代价大于收益）。缓解：单实例场景无实际
   影响（实测通过）；多实例场景靠监控对账。

**v2.1 稳定性自愈（2026-12-10，线上事故修复）**：

v2 接管模式运行 ~40min 后**整卡资源归零**（`ppu: 0`，MIG 资源
正常），后续 Pod 全部 `Insufficient ppu` Pending。事故链：

1. kubelet 在 13:05:47 断开整卡 ListAndWatch 流（v2 无日志，
   kubelet 侧 `ListAndWatch ended unexpectedly`，原因未复现——
   MIG 流与后续带 Allocate 负载的复测均未再断）；
2. 插件 handler 走 `stream.Context().Done()` 静默 `return nil`；
3. **kubelet 断流后不会重连**——必须插件重新 Register 才能重建
   流；v2 无 re-register 逻辑 → 双方死锁；
4. 枚举生产者每 10s 推 channel（容量 4）→ 断流 40s 后积满 →
   `update channel full`（Warning 级被淹没）→ 资源状态僵尸
   （kubelet 侧 endpoint unhealthy → capacity 0）。

v2.1 修复（`plugin.go`）：

- **watchdog re-register**：ListAndWatch 退出（任意路径）发
  `lwExit` 信号 → watchdog 自动重新 Register（指数退避 1s→30s，
  成功即止）——kubelet 收到 Register 重建 endpoint 与 ListAndWatch
  流，自愈闭环（NVIDIA/AMD 官方插件同款模式）；
- **Update 去重**：清单未变化跳过推送（`instancesEqual` 比较
  DeviceID 列表），channel 不再无谓积压；
- **日志升级**：ListAndWatch 退出/re-register/channel full 全部
  Error 级（本次事故 Warning 淹没是教训）；
- 单测 +3：`TestListAndWatchExitSignalsWatchdog`（ctx cancel 退出
  发信号）、`TestListAndWatchExitOnStop`（stop 退出发信号）、
  `TestUpdateSkipsUnchanged`（去重）。

修复后实测：带 Allocate 负载的 aiast 三场景全过，资源稳定
（`ppu: 15` + `ppu-28u.4g48gb: 2`），零断流零自愈触发（防线
就位，触发即自愈）。

**aiast（灵骏AI助手）协同验证（2026-12-10，v2.1 实测）**：

aiast 故障自愈给节点加 `aiph-unschedulable` 污点 + cordon 并
驱逐 Pod，自愈完成后恢复。HAMi 协同三场景：

| 场景 | 操作 | 结果 |
|---|---|---|
| 故障隔离 | cordon + taint `aiph-unschedulable=true:NoSchedule` | Pod Pending（HAMi 调度器尊重污点）✓ |
| 节点自愈 | uncordon + untaint | Pod 20s 内恢复 Running ✓ |
| 锁持有中驱逐 | Pod A bind 后立即强删，Pod B 立即创建 | B **5s Running，无死锁**——HAMi 对 pod 删除事件清理锁/记账 ✓ |

第三场景关键：确认 `HAMI_NODELOCK_EXPIRE` 锁不会因 Pod 被
aiast 驱逐而残留（无需等 30s 过期）。

### 7.5 调度增强：布局+拓扑注解与卡亲和（v3.7，2026-12-11 实测）

**动机**：MIG 实例在多卡间切分后，v2.1 的倒序 FirstFit 无卡归属概念——
多实例容器可能被排到互连性能最差的跨卡组合（如 ppu0-ppu15 仅 SYS=1），
单卡 2×MIG 的业务（推理双实例）也无法保证同卡聚集。

**组件与数据流**：

```
ppu-smi -L / topo -m                    HAMi scheduler
      │                                        ▲
      ▼                                         │ node watch
annotator（周期，fingerprint 去重）             │
      │ MergePatch                              │
      ▼                                         │
node 注解 alibabacloud.com/ppu-mig-layout ──────┘
{version, node, updatedAt,
 devices:[{id,card,numa,spec,gi,ci}],           ← 布局（CustomInfo 来源）
 topology:{pairs:[{a,b,score}]}}                ← 卡间互连分数
```

- **annotator**（`cmd/hami-ppu-device-plugin/annotator.go`，随插件
  systemd 部署）：周期（`--topo-annotate-interval`，默认 5min）
  收集全卡 compute instances + `topo -m` 矩阵，fingerprint 未变
  跳过 patch；`--kubeconfig`/`--node-name` 显式传参（本机
  `/etc/kubernetes/admin.conf`）；
- **拓扑分映射**：`ICN<n>`=n×100 > `PIX`=10 > `PXB`=9 > `PHB`=8
  > `NODE`=5 > `SYS`=1；非对称矩阵取两方向较强者；`topo -m` 列
  对齐按"表头首列名 ↔ 数据列 index-1"（实测 810E 输出格式）；
- **PPU 后端解析**（`pkg/device/ppu/layout.go`）：GetNodeDevices 按
  allocatable 实例序与注解 devices 声明序对齐，填充
  `CustomInfo["ppuCard"]`（int）/`CustomInfo["ppuDeviceID"]`（如
  `ppu0-gi4-ci0`）与 `Numa`；布局漂移时多出实例无卡归属（Fit 安全
  退化，不会错挂卡号）；
- **Fit 卡亲和分派**（`gpuPolicy` = pod 注解
  `hami.io/gpu-scheduler-policy` 或集群默认）：
  - `topology-aware`：单实例取边缘卡；多实例 C(n,k) 枚举组合取
    pair 分数最高（同卡 +300 加权；枚举超 10 万组退化贪心）；
  - `spread`：每实例一张卡（`pickSpread`），空闲卡不足时 Fit
    失败返回（不静默降级）；
  - 默认（binpack）：尽量少卡数，单卡 tightest-fit 优先，卡间
    tie 高卡号胜出（`pickBinpack`）；
  - 无卡归属（无注解/漂移）：保持 v2.1 倒序 FirstFit；
- **ScoreNode 碎片感知**：聚合度分 `(N-K)/(N-1)`（N=同 spec 实例
  数，K=占用卡数）——同卡聚合打高分、碎片化打低分；该分按
  `fragmentationScoreScale`（1e-4）缩放且不实现 `PolicyNeutralScore()`，
  仅作为节点占用分相同时的轻量 tie-break，避免覆盖节点 `binpack/spread`；
- **诊断日志**（InfoS 级，保留）：`Fit dispatch` 输出
  branch/candidates/hasCardInfo/gpuPolicy/cards——本次排障实锤
  走哪个分支的依据。
- **平台前置校验边界**：MIG 规格要求全部候选节点存在完整布局注解
  （设备条目与 allocatable 对齐）；`topology-aware` 额外要求
  `topology.pairs` 覆盖布局中全部物理卡对且分数为合法整数，否则
  平台拒绝提交并提示布局注解或拓扑信息缺失。平台仅对 PPU MIG 暴露
  卡级 `topology-aware`，整卡策略不接受卡级策略；节点级仅
  `binpack`/`spread`；`mutex` 未暴露为平台选项（PPU `Fit` 已按
  `Used>0` 独占拒绝）。

**E2E 实测**（810E，ppu0+ppu1 各 2×`28u.4g48gb`，集群默认
`gpuPolicy=spread`，hami-scheduler 滚动升级新二进制后）：

| 场景 | 预期 | 实测 | 证据 |
|---|---|---|---|
| 单容器 2×28u（spread） | 跨卡 | **通过** | Fit dispatch `branch="spread" candidates=4`；分配 `-3@card1 + -1@card0`（ppu1-gi4 + ppu0-gi4） |
| 单实例递减 ×4 | 依次占用 | **通过** | A→-3@ppu1，B→-2@ppu1，C→-1@ppu0，D→-0@ppu0（candidates 4→3→2→1） |
| 超卖防护（第 5 个 Pod） | Pending | **通过** | `FailedScheduling: 1 Insufficient alibabacloud.com/ppu-28u.4g48gb` |
| 资源释放恢复 | 删后可调度 | **通过** | 删除全部 Pod 后新建 Pod 立即 Ready |
| pod 记账注解 | 含虚拟设备 | **通过** | `hami.io/ppu-devices-allocated="<node>-ppu-28u.4g48gb-3,...;-1,...;..."` |
| 布局注解实时性 | 插件重启即刷 | **通过** | systemd restart → 注解 17→18 devices（4 MIG），Numa/score 全量正确 |

**已知限制（重申 §7.4a 风险 3）**：HAMi 的卡亲和决策作用于**记账层**
（虚拟设备选择），kubelet 侧 device plugin 分配（容器 env）与之
解耦——K8s device plugin 协议无"外部指定 device ID"通道，架构限制
维持。实测中 spread 决策 `-3@ppu1 + -1@ppu0` 跨卡正确，而容器 env
由 kubelet 独立选择。单实例/记账/防超卖不受影响。

**排障记录（教训）**：滚动升级期间旧 scheduler（stale devsm 缓存
+ 中间版本二进制）曾输出同卡分配的异常日志；重建（rollout restart）
后 Fit dispatch 日志实锤 spread 分支正确。**滚动升级后必须以
`Fit dispatch` 日志验证分支行为**，不能只看 `device allocate success`。

### 7.6 调度增强二期（v3.8）：可解释性与告警补强（2026-12-11 实测）

**动机**：对照官方 GPU 拓扑感知调度文档，机制层（单实例边缘卡/
多实例最优组合）已对齐，但两块短板：① 决策不可解释——`Fit
dispatch` 只打候选列表，运维看不到"选了谁、为什么"；② 拓扑缺失
**静默退化**——注解丢失时 Fit 无声回落 first-fit，只有 V(4) 日志
可见，故障可能长期潜伏。

**改动四件**：

1. **`Fit picked` 决策日志**（device.go）：`pickTopology` 改返回
   `(picked, score)`——单实例 score=被选实例与其他候选总分（最低）；
   多实例 score=组合两两总分（最高，同卡对=300）；**-1=注解缺失/
   损坏降级 binpack**（区别于真 0 分组合）；binpack/spread 分支
   score=0。贪心降级极端候选形态可能凑不齐时 Fit 整单拒绝重走
   （防少分配记假账）。两行日志（dispatch→picked）完整还原决策链。
2. **拓扑缺失告警**（GetNodeDevices）："MIG 资源存在 + 布局注解
   缺失/损坏"时 `EmitNodeWarningEvent`（reason `PPUMigLayoutMissing`，
   10min 去重窗口）+ InfoS 日志——`kubectl describe node` 直接可见，
   静默退化变显式告警。整卡节点（无 MIG 资源）不误报。
3. **annotator 事件化**（v3.8）：布局变化成功→Normal
   `PPULayoutUpdated`；采集失败→Warning `PPULayoutCollectFailed`；
   patch 失败→Warning `PPULayoutPatchFailed`。同 reason 进程内
   10min 节流（`eventMinInterval`），失败场景每 tick 重试但事件
   不刷屏。
4. **`ppu-mig-ctl` 运维脚本**（`scripts/ppu-mig-ctl.sh`）：附录 A
   手动流程封装为 `drain → enable/disable → verify → restore`
   三步命令。防坑内建：enable 前 `fuser` 硬检查（fd 未释放即拒绝，
   防半切分态）；verify 等 annotator/allocatable 收敛并三方核对；
   restore 防"忘记 uncordon/恢复 exporter"。

**实测**（810E，ppu0+ppu1 各 2×28u.4g48gb，滚动更新新二进制
md5 `fafee910`，2026-12-11）：

| 场景 | 预期 | 实测 | 证据 |
|---|---|---|---|
| topology-aware pod 2×28u | 同卡 + score=300 | **通过** | `Fit picked branch="topology" picked=[...-3@1, ...-2@1] score=300`（ppu1 双实例） |
| spread pod 1×28u | picked 行存在，score=0 | **通过** | `Fit picked branch="spread" picked=[...-1@0] score=0` |
| 删除布局注解 | 告警事件 | **通过** | 日志 `device.go:392 annotation missing` + Node Event `Warning PPUMigLayoutMissing`（13s 内出现），注解恢复后不再复发 |

**动态 MIG 路线决策**（对照官方文档后的分层结论）：**不复刻**
NVIDIA 动态 MIG 全量语义——`ppu-smi` 是运维级/整卡级操作、接口随
SDK 版本漂移、静态实例物理预切天然防 placement 重叠。走三层：
**A（已落地）**运维协议强化（ppu-mig-ctl 演练全闭环 + annotator
事件化，810E 实机验证 2026-12-11）；
**B（已落地）**静态布局规划器 `ppu-mig-planner.py`（需求向量→
枚举最优切分→ppu-mig-ctl 命令序列；目标序：最小缺口→最小浪费→
保留整卡→聚集切分；810E 实机 4 场景验证含现状幂等，2026-12-11）；
**C（已落地）**自动重切分 `ppu-mig-manager.py`（annotation 驱动
reconcile：config → planner 最小变更集 → ppu-mig-ctl 全链执行 →
state 写回；启动自愈 + 防重入 + 最小变更集；810E 实测扩容/缩减/
幂等/中断自愈，2026-12-14，§A.2）——对齐 NVIDIA MIG Manager 的
"决策与执行分离"形态，但**不做 Pod 级实时响应**（切分需 cordon +
驱逐，秒级响应无意义；上游以队列画像或计划窗口驱动 config）。
**D（远期）**HAMi 运行时增删实例，等阿里 SDK 支持实例级操作。

---

## 8. 分阶段实施

| 阶段 | 内容 | 交付 | 状态 |
|---|---|---|---|
| P1 | 整卡调度（单规格）+ 注册接线 + 单测 | 可在灵骏池调度整卡 Pod | **完成**（810E 真机验收通过，§7.4） |
| P2 | MIG 多规格（本文档全量范围）+ 容量指纹 + 真机验收 | 本设计验收完成 | 编码完成；**整卡链路 810E 实测通过**；**MIG 端到端经自研 `cmd/hami-ppu-device-plugin` 在 810E 打通**（§7.4a）；M890P 原生插件路径待验 |
| P2.5 | 调度增强（v3.7）：annotator 布局+拓扑注解、PPU 后端 CustomInfo 解析、Fit 卡亲和分派（topology-aware/spread/binpack）、ScoreNode 碎片感知、Fit dispatch 诊断日志 | 卡亲和调度上线 | **完成**（§7.5 E2E 实测：spread 跨卡/超卖防护/释放恢复全过，2026-12-11） |
| P2.6 | 启动防回归：`InitPPUDevice` 对**完全未配置**的 ppu 块返回 `(nil, nil)`，`InitDevicesWithConfig` 跳过注册；**半配置**（如缺 `migResourcePrefix`）仍 fail-fast。附 scheduler 包 init/sidecar 核算专项测试（`ppu_init_accounting_test.go`，5 用例）与 config 包 PPU opt-in 测试（`ppu_opt_in_test.go`，3 用例） | 无 ppu 块的既有部署升级后 scheduler 仍可启动（否则 `InitDevices` Fatal，P0） | **完成**（scheduler 包全量**首次**通过 51s；23 包全绿，2026-12-11） |
| P2.7 | 可解释性与告警补强（v3.8，§7.6）：`Fit picked` 决策日志（pickTopology 返回组合分数，-1=注解缺失降级）、`PPUMigLayoutMissing` 拓扑缺失 Node Event（10min 去重）、annotator 事件化（Updated/CollectFailed/PatchFailed）、`ppu-mig-ctl` 运维脚本 | 决策可解释（dispatch→picked 两行还原决策链）；静默退化变显式告警；MIG 切分运维三步化 | **完成**（24 包全绿；810E 实测 topology score=300/告警事件 13s 出现，2026-12-11） |
| P2.8 | B 层静态布局规划器（v3.9，本节）：`scripts/ppu-mig-planner.py`——需求向量（HAMi 记账口径）→ 枚举 16 卡切分组合 → 最优布局 + `ppu-mig-ctl` 命令序列；目标序：最小缺口→最小浪费→保留整卡→聚集切分；`--self-test` 断言 + `--demand-file`/`--demo`/`--current` 模式；文档 DEPLOY.md §A.1 | "每张卡切什么"从运维经验变为可复核计算；缺口显式提示（40×28u 上限 32 缺 8）；与 A 层 ppu-mig-ctl 无缝衔接 | **完成**（810E 实机 4 场景验证：现状幂等 14+2/扩容 12+4/纯整卡全恢复 W=16/demand-file，2026-12-11） |
| P2.9 | 8g96gb 首切 + 布局注解时序修复（v3.9.1）：① 810E 首切 8g96gb 档位（GI Profile ID 3 + CI 64u.8g96gb Profile ID 18）全闭环；② **CheckHealth 指纹并入 `layout@<updatedAt>`**——注解晚于 allocatable 到达时（annotator 5min 周期 vs 插件 10s 枚举）CustomInfo 卡号停留在旧注解直到下次 allocatable 变化才自愈（64u 首切实锤：`hasCardInfo=false @-1` 退化 default 分支；修复后 `hasCardInfo=true @3 branch=spread`）；③ planner `--current NODE` 变更集模式（读注解对比目标，复用已有 MIG 卡，只输出需变更的卡，DEPLOY.md C.8 回滚预案） | 新档位零盲区上线（planner 输出的每条命令均实机验证过）；卡号信息在注解收敛后 15s ticker 内自动刷新，无需人为触发 allocatable 变化 | **完成**（24 包全绿；810E 实测修复前后对比 `false @-1 default` → `true @3 spread`，2026-12-11） |
| P2.10 | 自动重切分：`ppu-mig-manager.py`（v3.9.2，§A.2，810E 版 MIG Manager）——annotation 驱动 reconcile 循环：config annotation（planner demand 语法）→ plan_changes 最小变更集 → ppu-mig-ctl 全链执行（drain→disable/enable→verify→restore）→ state/applied-config 写回。状态机防重入；**启动自愈**（stale applying + cordon/exporter 残留检测 → 幂等 restore）；error 需人工清 state 重试；缺口执行最优可达并标注 shortage | 运维/上层只改一个 annotation 即完成重切分（对齐 NVIDIA MIG Manager 形态，决策与执行分离）；执行链全程 journal 可审计；硬中断不落坏态 | **完成**（810E 实测：扩容 add4=[2,3] converged 8==8==8、缩减 del4=[3,2] converged 4==4==4、幂等 idle、伪造中断自愈，2026-12-14） |
| P2.11 | 动态 MIG 差距收口（v3.9.3，§A.2/A.3，对标 NVIDIA MIG Manager 六项差距）：① **占用驱逐**——manager 变更集执行顺序改为 cordon→evict→drain→disable/enable→verify→restore；占用识别读 Pod 注解 `hami.io/ppu-devices-to-allocate`（UUID `<node>-<spec>-<idx>` 的 idx 按 `bySpec[spec]` 声明序对齐物理卡，与 device.go Fit 同一映射），非 HAMi Pod 由 drain fd 检查兜底；② **实例级排障命令** `recreate-mig <卡> <gi>`（§A.3）——ppu-smi GI/CI 实例级 API（-lgi/-lci/-dci/-dgi/-cgi placement，两级删除同构 nvidia-smi）：同档位原位重建单 GI，同卡邻居不动；manager 变更集保持整卡粒度（实例级清空产生"幽灵卡"：MIG mode 开但无实例、布局注解无记录→plan_changes pool 缺失）。表格列间空格对齐、行首 `\|` 占 awk `$1`（`-F'\|'` 分列恒空，810E 实锤） | 驱逐自动化：HAMi Pod 精确驱逐（journal 审计），消除"切分前手工清 Pod"的运维暗账；实例级把"单实例僵死→整卡重建"降为"单 GI 原位重建"（不伤邻居）；排障命令进 ppu-mig-ctl usage | **完成**（810E 实测：`evicting pod default/evict-test on cards [1]` 精确命中→disable 0,1→converged 0==0==0→16/0→回基线 success；`recreate-mig 2 0`：-dci/-dgi/-cgi 全成功，GI 0 新 UUID、GI 4 原样，2026-12-14） |
| P2.12 | 多节点预优化（v3.9.4，§A.4）：① **DaemonSet 化**（`ppu-mig-ds.yaml` + `ppu-mig-ds-deploy.sh`）——容器仅作启动器，`nsenter --target 1` 全宿主执行 manager（宿主 python3/kubectl/ppu-smi/systemctl/fuser 原样可用，**manager/ctl 代码零改动**）；鉴权 ServiceAccount + 手动 Secret 长效 token（K8s 1.24+ 不过期；本环境 v1.28.15），RBAC 限权 nodes/pods/configmaps（不用 admin.conf：仅 master 有且 cluster-admin 过权）；② **ConfigMap 档位**（manager `read_config`）——配置来源优先级：node annotation（直配/调试）> node label `ppu-mig-config-profile` + ConfigMap `kube-system/ppu-mig-config` data[档位]（集群级统一视图，NVIDIA ClusterPolicy 形态；label 值不含 `=,/` 绕开 label 值约束）> disabled；档位缺失显式 error 不静默；③ 队列画像驱动（第 3 缺口）依赖 per-MIG 监控数据源，未实现 | 多节点接入时零代码变更：分发脚本目录 + 镜像（ctr export/import，util-linux nsenter 即可）→ 跑 deploy 脚本；切档动作从逐台 annotate 变为集群级 label；配置视图统一进 ConfigMap | **完成**（810E 单节点 1 副本 DS 实测：annotation 直配回归 `source=annotation`、label=training 读链通、label=baseline 切回 `source=profile:baseline` converged 4==4==4、清理后基线 14/4 exporter active；实锤修复 downward API `spec.nodeName`（metadata.name 是 Pod 名致 manager 空转）、`kubectl annotate` 无 `--ignore-not-found`（删除命令静默失败致 annotation 残留），2026-12-14） |
| P3（后续，不在本评审范围） | ① per-规格 ResourceQuota（扩展 `ResourceNames` 为列表）；② 超节点拓扑承接：将阿里超节点层级标签映射到 `--topology-tier-labels`/superpod 体系，验证成组调度在 HAMi 侧的等价性（§6.6）；③ HAMi 动态管理 MIG 实例（经 `ppu-smi`，接口随 SDK 版本变化，需版本探测与兼容层）；④ `gpu-scheduler-policy` 细化 | 另立设计 |

---

## 9. 开放问题（请评审决策）

1. **Type 编码格式**：`"ppu-1u.2g24gb"`（资源名后缀）vs 完整资源名。本方案取
   前者（注解更短，解码上下文足够）。
2. **混合规格拒绝**是否过严：现状单容器同时请求两种 ppu-* 资源会被拒绝。若真实
   业务存在该需求，需扩展 `ContainerDeviceRequest` 为列表（核心接口改动）。
3. **CommonWord 命名（已定案）**：`"PPU"`。注解 key **硬编码小写**
   （`hami.io/ppu-devices-to-allocate` / `-allocated`），与 CommonWord 解耦
   （§4.2，awsneuron 先例），不存在 `hami.io/PPU-devices-*` 大小写敏感问题。
4. **默认启用（已定案）**：ppu 配置块默认渲染（后端默认启用，同 awsneuron；
    `InitDevicesWithConfig` 对空配置天然跳过）；`devices.ppu.enabled` 开关沿用
    vastai/biren/tecorigin 语义——只控制 `customresources` 是否注册进
    kube-scheduler extender 的 managedResources（§6.8），不作为后端启停开关。
    （2026-12-11 实现对齐：`InitPPUDevice` 对完全未配置的 ppu 块返回
    `(nil, nil)`，`config.go` 的 `initializeDevice` 跳过注册；缺字段的
    半配置仍 fail-fast，见 §8 P2.6。）
5. **虚拟 UUID 是否暴露给用户注解**（`use-ppu-uuid`）：UUID 是 HAMi 构造的记账
   ID，非真实设备序列号，用户拿不到有效值。是否保留该过滤能力或文档标注"仅运维
   用于节点级指定"。
6. **未识别 ppu-* 资源的告警级别**（§6.7）：默认方案是 warning 日志 + 安全降级
   （不接管）。备选：配置项 `strictMIGFormat: true` 时对未识别格式 fail-closed
   （webhook 拒绝），防止阿里新增规格后出现"部分 Pod 走 HAMi、部分走原生"的混合
   管理面。需评审权衡：降级保可用性 vs fail-closed 保管理面一致性。
