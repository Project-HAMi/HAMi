package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device/ppu"
)

// Annotator 周期采集 MIG 布局与卡间拓扑，写入节点注解
// alibabacloud.com/ppu-mig-layout（协议见 pkg/device/ppu/layout.go）。
// HAMi PPU 后端解析该注解执行卡亲和与 topology-aware 调度；注解缺失
// 或本组件不可用时后端退化为 v2.1 的倒序独占调度，功能不受损。
//
// 数据源：ppu-smi -L（设备清单）、ppu-smi mig -lci（GI/CI 对齐）、
// ppu-smi topo -m（PPU 互联矩阵 + NUMA 亲和）。
//
// 布局变化、采集/写入失败会发 Node Event（kubectl describe node 可见），
// 同 reason 在 eventMinInterval 内只发一条，防止每 tick 刷事件。
type Annotator struct {
	enumerator *Enumerator
	nodeName   string
	client     kubernetes.Interface

	// lastFingerprint 上次成功写入的布局指纹（不含时间戳），用于变化检测。
	lastFingerprint string

	// lastEventAt 按 reason 记录上次事件时间，进程内节流。
	lastEventAt map[string]time.Time
}

// eventMinInterval 限制同一 reason 的 Node Event 频率。
const eventMinInterval = 10 * time.Minute

// NewAnnotator 创建注解器。kubeconfig 为空时尝试 in-cluster 配置；
// 两者都不可用时返回 nil（调用方按无注解运行，仅记录告警）。
func NewAnnotator(enumerator *Enumerator, nodeName, kubeconfig string) *Annotator {
	var cfg *rest.Config
	var err error
	if kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			klog.Errorf("load kubeconfig %s: %v, layout annotation disabled", kubeconfig, err)
			return nil
		}
	} else {
		cfg, err = rest.InClusterConfig()
		if err != nil {
			klog.Errorf("in-cluster config unavailable: %v, layout annotation disabled (use --kubeconfig on non-DaemonSet deployments)", err)
			return nil
		}
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("build kubernetes client: %v, layout annotation disabled", err)
		return nil
	}
	return &Annotator{enumerator: enumerator, nodeName: nodeName, client: clientset, lastEventAt: map[string]time.Time{}}
}

// Run 周期采集并写入注解，直到 ctx 结束。采集失败保留上次注解。
func (a *Annotator) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	a.reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.reconcile(ctx)
		}
	}
}

func (a *Annotator) reconcile(ctx context.Context) {
	anno, err := a.collect(ctx)
	if err != nil {
		klog.Errorf("collect layout: %v, keeping last annotation", err)
		a.emitEvent(ctx, corev1.EventTypeWarning, "PPULayoutCollectFailed",
			fmt.Sprintf("ppu-smi layout collection failed, keeping the last annotation: %v", err))
		return
	}
	fingerprint := layoutFingerprint(anno)
	if fingerprint == a.lastFingerprint {
		return
	}
	raw, err := json.Marshal(anno)
	if err != nil {
		klog.Errorf("marshal layout annotation: %v", err)
		return
	}
	patch := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]string{ppu.LayoutAnnotationKey: string(raw)},
		},
	}
	data, err := json.Marshal(patch)
	if err != nil {
		klog.Errorf("marshal node patch: %v", err)
		return
	}
	if _, err := a.client.CoreV1().Nodes().Patch(ctx, a.nodeName, types.MergePatchType, data, metav1.PatchOptions{}); err != nil {
		klog.Errorf("patch node %s layout annotation: %v", a.nodeName, err)
		a.emitEvent(ctx, corev1.EventTypeWarning, "PPULayoutPatchFailed",
			fmt.Sprintf("patching the ppu-mig-layout annotation failed: %v", err))
		return
	}
	a.lastFingerprint = fingerprint
	klog.Infof("layout annotation updated on node %s: %d device(s), %d pair(s)", a.nodeName, len(anno.Devices), len(anno.Topology.Pairs))
	a.emitEvent(ctx, corev1.EventTypeNormal, "PPULayoutUpdated",
		fmt.Sprintf("MIG layout annotation updated: %d device(s), %d topology pair(s)", len(anno.Devices), len(anno.Topology.Pairs)))
}

// emitEvent 发送 Node 事件；同 reason 在 eventMinInterval 内只发一条。
// 获取 Node 失败（如 API 不可达）时静默返回，下个周期重试。
func (a *Annotator) emitEvent(ctx context.Context, eventType, reason, message string) {
	if a.client == nil {
		return
	}
	if last, ok := a.lastEventAt[reason]; ok && time.Since(last) < eventMinInterval {
		return
	}
	node, err := a.client.CoreV1().Nodes().Get(ctx, a.nodeName, metav1.GetOptions{})
	if err != nil {
		klog.Errorf("get node %s for event: %v", a.nodeName, err)
		return
	}
	now := metav1.Now()
	event := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s.%x", a.nodeName, now.UnixNano()),
			Namespace: corev1.NamespaceDefault,
		},
		InvolvedObject: corev1.ObjectReference{
			Kind:       "Node",
			Name:       node.Name,
			UID:        node.UID,
			APIVersion: "v1",
		},
		Reason:         reason,
		Message:        message,
		Type:           eventType,
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
		Source:         corev1.EventSource{Component: "hami-ppu-device-plugin", Host: a.nodeName},
	}
	if _, err := a.client.CoreV1().Events(corev1.NamespaceDefault).Create(ctx, event, metav1.CreateOptions{}); err != nil {
		klog.Errorf("create node event: %v", err)
		return
	}
	a.lastEventAt[reason] = time.Now()
}

// collect 组装一次完整的布局注解。
func (a *Annotator) collect(ctx context.Context) (*ppu.LayoutAnnotation, error) {
	cards, err := a.enumerator.ListCards(ctx)
	if err != nil {
		return nil, fmt.Errorf("ppu-smi -L: %w", err)
	}
	ciByPPU := map[int][]MigComputeInstance{}
	if cis, err := a.enumerator.ListComputeInstances(ctx); err != nil {
		klog.Warningf("ppu-smi mig -lci: %v, GI/CI fields will be omitted", err)
	} else {
		ciByPPU = GroupByPPU(cis)
	}
	topoOut, err := a.enumerator.run(ctx, "topo", "-m")
	if err != nil {
		return nil, fmt.Errorf("ppu-smi topo -m: %w", err)
	}
	topo := ParseTopoMatrix(topoOut)
	if topo == nil {
		return nil, fmt.Errorf("ppu-smi topo -m: no PPU matrix found")
	}

	anno := &ppu.LayoutAnnotation{
		Version:   1,
		Node:      a.nodeName,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Topology:  ppu.LayoutTopology{Pairs: topo.LayoutPairs()},
	}
	for _, card := range cards {
		cis := ciByPPU[card.PPU]
		if len(card.MIGs) == 0 {
			anno.Devices = append(anno.Devices, ppu.LayoutDevice{
				ID:   fmt.Sprintf("ppu%d", card.PPU),
				Card: card.PPU,
				Numa: topo.Numa[card.PPU],
				Spec: "ppu",
			})
			continue
		}
		for j := range card.MIGs {
			inst := DeviceInstance{Card: card, MIG: &card.MIGs[j], GIID: -1}
			// lci 输出与 -L 的 MIG 实例按序对齐（同源驱动枚举，实测一致）。
			if j < len(cis) && cis[j].Spec == card.MIGs[j].Spec {
				inst.GIID = cis[j].GIID
				inst.CIID = cis[j].CIID
			} else {
				klog.Warningf("card %d MIG %d: lci alignment missing in layout", card.PPU, j)
			}
			anno.Devices = append(anno.Devices, ppu.LayoutDevice{
				ID:   inst.DeviceID(),
				Card: card.PPU,
				Numa: topo.Numa[card.PPU],
				Spec: "ppu-" + strings.ToLower(card.MIGs[j].Spec),
				GI:   inst.GIID,
				CI:   inst.CIID,
			})
		}
	}
	if len(anno.Devices) == 0 {
		return nil, fmt.Errorf("no devices enumerated")
	}
	return anno, nil
}

// layoutFingerprint 序列化布局的数据部分（不含时间戳），供变化检测。
func layoutFingerprint(anno *ppu.LayoutAnnotation) string {
	body := struct {
		Devices  []ppu.LayoutDevice `json:"devices"`
		Topology ppu.LayoutTopology `json:"topology"`
	}{Devices: anno.Devices, Topology: anno.Topology}
	raw, err := json.Marshal(body)
	if err != nil {
		return ""
	}
	return string(raw)
}

// TopoInfo 是 ppu-smi topo -m 矩阵的解析结果。
type TopoInfo struct {
	// Pairs 以 PPU 卡号对（升序）为键存放互联分数。矩阵非对称
	//（PPU0→PPU1=PIX 而 PPU1→PPU0=ICN2），双方向取较强者。
	Pairs map[[2]int]int
	// Numa 是 PPU 卡号到 NUMA 节点的映射，取 NUMA Affinity 区间的
	// 最小值（810E：PPU0-3,8-11→4，PPU4-7,12-15→0）。
	Numa map[int]int
}

// LayoutPairs 按 LayoutPair 列表输出，卡号升序稳定序列化。
func (t *TopoInfo) LayoutPairs() []ppu.LayoutPair {
	if t == nil {
		return nil
	}
	keys := make([][2]int, 0, len(t.Pairs))
	for k := range t.Pairs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	pairs := make([]ppu.LayoutPair, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, ppu.LayoutPair{
			A:     fmt.Sprintf("ppu%d", k[0]),
			B:     fmt.Sprintf("ppu%d", k[1]),
			Score: t.Pairs[k],
		})
	}
	return pairs
}

var (
	topoFieldSplit = regexp.MustCompile(`\s{2,}`)
	topoICNRe      = regexp.MustCompile(`^ICN(\d+)$`)
	topoDeviceRe   = regexp.MustCompile(`^(PPU|NIC)(\d+)$`)
)

// ParseTopoMatrix 解析 ppu-smi topo -m 输出。返回 nil 表示输出中没有
// 可识别的 PPU 矩阵。矩阵非对称（与 nvidia-smi topo -M 的对称输出不
// 同），两个方向取分数较高者；连接值到分数的映射对齐 Legend：
// ICN<n> = n*100 > PIX = 10 > PXB = 9 > PHB = 8 > NODE = 5 > SYS = 1。
func ParseTopoMatrix(out string) *TopoInfo {
	scanner := bufio.NewScanner(strings.NewReader(out))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var header []string
	info := &TopoInfo{Pairs: map[[2]int]int{}, Numa: map[int]int{}}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), " ")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "Legend") {
			continue
		}
		fields := topoFieldSplit.Split(strings.TrimSpace(line), -1)
		if len(fields) < 2 {
			continue
		}
		if header == nil {
			// 表头行：首列为空，其余为列名（PPU0-15, NIC0-5, 尾部
			// 是 CPU Affinity 与 NUMA Affinity 两个标签列）。
			if strings.HasPrefix(fields[0], "PPU") {
				header = fields
			}
			continue
		}
		rowKind, rowIdx, ok := parseTopoDevice(fields[0])
		if !ok || rowKind != "PPU" {
			continue
		}
		// 表头首列在 TrimSpace 后即为第一个列名，而数据行首列是行
		// 名，因此数据列 j 对应 header[j-1]。
		for j := 1; j < len(fields) && j <= len(header); j++ {
			colName := header[j-1]
			if colName == "CPU Affinity" {
				continue
			}
			if colName == "NUMA Affinity" {
				if numa, ok := parseNumaRange(fields[j]); ok {
					info.Numa[rowIdx] = numa
				}
				break
			}
			colKind, colIdx, ok := parseTopoDevice(colName)
			if !ok || colKind != "PPU" || colIdx == rowIdx {
				continue
			}
			score := connectScore(fields[j])
			if score <= 0 {
				continue
			}
			key := [2]int{min(rowIdx, colIdx), max(rowIdx, colIdx)}
			if score > info.Pairs[key] {
				info.Pairs[key] = score
			}
		}
	}
	if len(info.Numa) == 0 && len(info.Pairs) == 0 {
		return nil
	}
	return info
}

// parseTopoDevice 解析 "PPU3"/"NIC1" 形态的行列名。
func parseTopoDevice(name string) (string, int, bool) {
	m := topoDeviceRe.FindStringSubmatch(name)
	if m == nil {
		return "", 0, false
	}
	idx, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	return m[1], idx, true
}

// connectScore 把拓扑连接值映射为分数（对齐 topo -m Legend）。
func connectScore(token string) int {
	token = strings.TrimSpace(token)
	switch token {
	case "X", "":
		return 0
	case "PIX":
		return 10
	case "PXB":
		return 9
	case "PHB":
		return 8
	case "NODE":
		return 5
	case "SYS":
		return 1
	}
	if m := topoICNRe.FindStringSubmatch(token); m != nil {
		n, err := strconv.Atoi(m[1])
		if err == nil && n > 0 {
			return n * 100
		}
	}
	return 0
}

// parseNumaRange 解析 NUMA Affinity 列：区间（"4-7"）取最小值，单个
// 数字原样返回。
func parseNumaRange(field string) (int, bool) {
	field = strings.TrimSpace(field)
	if field == "" {
		return 0, false
	}
	if idx := strings.IndexByte(field, '-'); idx > 0 {
		field = field[:idx]
	}
	n, err := strconv.Atoi(strings.TrimSpace(field))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// resolveNodeName 返回节点名：显式 flag 优先，否则用主机名。
func resolveNodeName(flagName string) string {
	if flagName != "" {
		return flagName
	}
	hostname, err := os.Hostname()
	if err != nil {
		klog.Errorf("hostname: %v", err)
		return ""
	}
	return hostname
}
