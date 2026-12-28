/*
Copyright 2026 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package ppu schedules Alibaba Cloud PPU whole cards and MIG instances that
// the external ack-ppu-device-plugin reports as extended resources. Device
// discovery, instance creation and container mounting stay with the vendor
// plugin; this backend only takes over the placement decision. Every
// allocatable unit is scheduled exclusively: Count 1, Used 0 or 1, no
// time-slicing.
package ppu

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
)

const (
	// PPUDevice is the device type carried in ContainerDeviceRequest.Type and
	// the PodDevices key. It must equal CommonWord: the scheduler resolves the
	// backend from DevicesMap by the request type and keys every allocation
	// record with it.
	PPUDevice = "PPU"

	// PPUCommonWord is the vendor word registered in DevicesMap.
	PPUCommonWord = "PPU"

	// PPUInRequestDevices records the devices HAMi intends to allocate.
	// Annotation keys are hardcoded lowercase, decoupled from CommonWord
	// (the awsneuron precedent), so no capital letters can leak into them.
	PPUInRequestDevices = "hami.io/ppu-devices-to-allocate"

	// PPUSupportDevices records the devices HAMi has allocated; usage is
	// restored from it after a scheduler restart.
	PPUSupportDevices = "hami.io/ppu-devices-allocated"

	// PPUUseUUID and PPUNoUseUUID constrain allocation to (or away from) the
	// given virtual device ids.
	PPUUseUUID   = "hami.io/use-ppu-uuid"
	PPUNoUseUUID = "hami.io/nouse-ppu-uuid"

	// PPUMemoryLabel carries the whole-card memory on the node, e.g. "98304MiB".
	PPUMemoryLabel = "aliyun.accelerator/ppu_mem"

	// fragmentationScoreScale keeps card-packing preference as a tie-break below
	// the scheduler's node occupancy score, so node binpack/spread stays primary.
	fragmentationScoreScale float32 = 0.0001
)

// migSpecRegex parses the MIG spec identifier carried inside resource names
// and device types: ppu-<compute shares>u.<memory shares>g<memory gb>gb,
// e.g. ppu-1u.2g24gb. New vendor specs matching this grammar are picked up
// without a chart change; anything else under the MIG prefix stays with the
// native scheduler and is surfaced as a warning.
var migSpecRegex = regexp.MustCompile(`^ppu-(\d+)u\.(\d+)g(\d+)gb$`)

// PPUConfig configures the PPU backend.
type PPUConfig struct {
	// ResourceCountName is the whole-card resource, e.g. alibabacloud.com/ppu.
	ResourceCountName string `yaml:"resourceCountName"`

	// MIGResourcePrefix is the common prefix of every MIG resource, e.g.
	// alibabacloud.com/ppu-. It must extend ResourceCountName with "-".
	MIGResourcePrefix string `yaml:"migResourcePrefix"`
}

// PPUDevices holds the configured resource names of the PPU backend.
type PPUDevices struct {
	resourceCountName string
	migResourcePrefix string
}

// InitPPUDevice validates the configuration and registers the pod annotation
// keys. A cluster that carries no ppu block at all gets (nil, nil) so
// InitDevicesWithConfig skips this backend and keeps scheduler startup
// working for deployments that never opted in. A partially configured block
// still fails to start rather than silently drop every PPU pod onto the
// default binder.
func InitPPUDevice(config PPUConfig) (device.Devices, error) {
	if config == (PPUConfig{}) {
		return nil, nil
	}
	if config.ResourceCountName == "" {
		return nil, errors.New("ppu: resourceCountName must not be empty")
	}
	if config.MIGResourcePrefix == "" {
		return nil, errors.New("ppu: migResourcePrefix must not be empty")
	}
	if !strings.HasPrefix(config.MIGResourcePrefix, config.ResourceCountName+"-") {
		return nil, fmt.Errorf("ppu: migResourcePrefix %q must start with %q", config.MIGResourcePrefix, config.ResourceCountName+"-")
	}
	if _, ok := device.InRequestDevices[PPUCommonWord]; !ok {
		device.InRequestDevices[PPUCommonWord] = PPUInRequestDevices
		device.SupportDevices[PPUCommonWord] = PPUSupportDevices
	}
	return &PPUDevices{
		resourceCountName: config.ResourceCountName,
		migResourcePrefix: config.MIGResourcePrefix,
	}, nil
}

func (dev *PPUDevices) CommonWord() string {
	return PPUCommonWord
}

// resourceSpec strips the resource-group prefix from a fully qualified
// resource name: alibabacloud.com/ppu-1u.2g24gb -> ppu-1u.2g24gb. The spec is
// the value stored in DeviceInfo.Type and the pod annotation Type field.
func resourceSpec(name string) string {
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		return name[idx+1:]
	}
	return name
}

// matchResource reports whether name is a PPU resource this backend handles,
// returning the spec identifier and whether the resource names a MIG instance.
func (dev *PPUDevices) matchResource(name string) (spec string, isMIG bool, ok bool) {
	if name == dev.resourceCountName {
		return resourceSpec(name), false, true
	}
	if strings.HasPrefix(name, dev.migResourcePrefix) {
		spec = resourceSpec(name)
		if migSpecRegex.MatchString(spec) {
			return spec, true, true
		}
	}
	return "", false, false
}

// matchSpec reports whether typ is a spec identifier this backend produces:
// "ppu" for the whole card, "ppu-<N>u.<M>g<K>gb" for a MIG instance.
func (dev *PPUDevices) matchSpec(typ string) (spec string, isMIG bool, ok bool) {
	if typ == resourceSpec(dev.resourceCountName) {
		return typ, false, true
	}
	if migSpecRegex.MatchString(typ) {
		return typ, true, true
	}
	return "", false, false
}

// resourceRequest collects the PPU resources of one resource list with their
// counts. A value that cannot form a valid count is an error: treating the
// container as device-less would let it schedule with no device.
func (dev *PPUDevices) resourceRequest(list corev1.ResourceList, ctr *corev1.Container) (map[string]int64, error) {
	requests := make(map[string]int64)
	for name, quantity := range list {
		resName := string(name)
		spec, _, ok := dev.matchResource(resName)
		if !ok {
			if strings.HasPrefix(resName, dev.migResourcePrefix) {
				klog.Warningf("ignoring ppu resource with unrecognized spec format; it stays with the native scheduler; container=%s resource=%s", ctr.Name, resName)
			}
			continue
		}
		count, isInteger := quantity.AsInt64()
		if !isInteger {
			return nil, &device.ErrInvalidDeviceRequest{
				Container: ctr.Name,
				Device:    "ppu",
				Reason:    fmt.Sprintf("device count %s for %s is not a plain integer", quantity.String(), resName),
			}
		}
		if count < 0 {
			return nil, &device.ErrInvalidDeviceRequest{
				Container: ctr.Name,
				Device:    "ppu",
				Reason:    fmt.Sprintf("device count %d for %s is out of range", count, resName),
			}
		}
		requests[spec] = count
	}
	return requests, nil
}

// containerRequest resolves the single PPU spec a container requests. A
// container may request at most one spec; requesting two is an error rather
// than a silent drop, because a request carries exactly one spec. An explicit
// zero count means "no device" for that resource, mirroring the other
// backends. The same resource present in both limits and requests counts
// once, limits first.
func (dev *PPUDevices) containerRequest(ctr *corev1.Container) (string, int64, error) {
	limits, err := dev.resourceRequest(ctr.Resources.Limits, ctr)
	if err != nil {
		return "", 0, err
	}
	requests, err := dev.resourceRequest(ctr.Resources.Requests, ctr)
	if err != nil {
		return "", 0, err
	}
	spec := ""
	count := int64(0)
	for s, c := range limits {
		if c <= 0 {
			continue
		}
		if spec != "" {
			return "", 0, &device.ErrInvalidDeviceRequest{
				Container: ctr.Name,
				Device:    "ppu",
				Reason:    fmt.Sprintf("requests multiple PPU specs %q and %q; a container may request one spec", spec, s),
			}
		}
		spec, count = s, c
	}
	for s, c := range requests {
		if _, inLimits := limits[s]; inLimits {
			continue
		}
		if c <= 0 {
			continue
		}
		if spec != "" {
			return "", 0, &device.ErrInvalidDeviceRequest{
				Container: ctr.Name,
				Device:    "ppu",
				Reason:    fmt.Sprintf("requests multiple PPU specs %q and %q; a container may request one spec", spec, s),
			}
		}
		spec, count = s, c
	}
	if spec == "" {
		return "", 0, nil
	}
	return spec, count, nil
}

// checkPodSpecConsistency rejects pods whose containers request more than one
// PPU spec. A scheduling request carries one spec for the whole pod, so the
// spec cannot differ per container.
func (dev *PPUDevices) checkPodSpecConsistency(pod *corev1.Pod) error {
	spec := ""
	for i := range pod.Spec.InitContainers {
		s, count, err := dev.containerRequest(&pod.Spec.InitContainers[i])
		if err != nil {
			return err
		}
		if count == 0 {
			continue
		}
		if spec == "" {
			spec = s
		} else if spec != s {
			return &device.ErrInvalidDeviceRequest{
				Container: pod.Spec.InitContainers[i].Name,
				Device:    "ppu",
				Reason:    fmt.Sprintf("pod containers request multiple PPU specs %q and %q; all containers must request the same spec", spec, s),
			}
		}
	}
	for i := range pod.Spec.Containers {
		s, count, err := dev.containerRequest(&pod.Spec.Containers[i])
		if err != nil {
			return err
		}
		if count == 0 {
			continue
		}
		if spec == "" {
			spec = s
		} else if spec != s {
			return &device.ErrInvalidDeviceRequest{
				Container: pod.Spec.Containers[i].Name,
				Device:    "ppu",
				Reason:    fmt.Sprintf("pod containers request multiple PPU specs %q and %q; all containers must request the same spec", spec, s),
			}
		}
	}
	return nil
}

func (dev *PPUDevices) MutateAdmission(ctr *corev1.Container, pod *corev1.Pod) (bool, error) {
	spec, count, err := dev.containerRequest(ctr)
	if err != nil {
		klog.ErrorS(err, "invalid ppu device request", "container", ctr.Name)
		return false, err
	}
	if count == 0 {
		return false, nil
	}
	klog.InfoS("Detected ppu device request", "container", ctr.Name, "spec", spec, "deviceCount", count)
	if err := dev.checkPodSpecConsistency(pod); err != nil {
		klog.ErrorS(err, "invalid ppu device request", "container", ctr.Name)
		return false, err
	}
	return true, nil
}

func (dev *PPUDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	klog.V(5).InfoS("Start to count ppu devices for container", "container", ctr.Name)
	_, count, err := dev.containerRequest(ctr)
	if err != nil {
		klog.ErrorS(err, "invalid ppu device request", "container", ctr.Name)
		return device.ContainerDeviceRequest{}, err
	}
	if count == 0 {
		return device.ContainerDeviceRequest{}, nil
	}
	klog.InfoS("Detected ppu device request", "container", ctr.Name, "deviceCount", count)
	return device.ContainerDeviceRequest{
		Nums: count,
		Type: PPUDevice,
	}, nil
}

// requestSpec resolves which PPU spec a request allocates for. The request
// type carries only the backend's common word (it is also the PodDevices
// key), so the spec is recovered from the pod's containers, which carry the
// actual resource names. Admission guarantees every container of a pod
// requests the same spec, so the first container's request wins.
func (dev *PPUDevices) requestSpec(request device.ContainerDeviceRequest, pod *corev1.Pod) string {
	if _, _, ok := dev.matchSpec(request.Type); ok {
		return request.Type
	}
	if pod == nil {
		return ""
	}
	for i := range pod.Spec.InitContainers {
		if spec, count, err := dev.containerRequest(&pod.Spec.InitContainers[i]); err == nil && count > 0 {
			return spec
		}
	}
	for i := range pod.Spec.Containers {
		if spec, count, err := dev.containerRequest(&pod.Spec.Containers[i]); err == nil && count > 0 {
			return spec
		}
	}
	return ""
}

func (dev *PPUDevices) GetNodeDevices(n corev1.Node) ([]*device.DeviceInfo, error) {
	type specEntry struct {
		spec  string
		count int64
	}
	var entries []specEntry
	for name, quantity := range n.Status.Allocatable {
		spec, _, ok := dev.matchResource(string(name))
		if !ok {
			continue
		}
		count, isInteger := quantity.AsInt64()
		if !isInteger || count <= 0 {
			continue
		}
		entries = append(entries, specEntry{spec: spec, count: count})
	}
	if len(entries) == 0 {
		return []*device.DeviceInfo{}, fmt.Errorf("device not found %s", dev.resourceCountName)
	}
	// Deterministic order across the allocatable map iteration: stable
	// device indexes keep virtual ids and accounting reproducible after a
	// driver re-partition that keeps the spec set.
	sort.Slice(entries, func(i, j int) bool { return entries[i].spec < entries[j].spec })
	layout := parseLayoutIndex(&n)
	if layout == nil {
		hasMig := false
		for _, entry := range entries {
			if migSpecRegex.MatchString(entry.spec) {
				hasMig = true
				break
			}
		}
		// 布局注解缺失/损坏而节点带 MIG 资源：调度退化为无卡归属的
		// FirstFit（v2.1 行为），发 Node 事件提醒运维，否则静默退化
		// 只在 V(4) 日志里可见。10 分钟去重窗口防刷屏。
		if hasMig {
			klog.InfoS("ppu-mig-layout annotation missing or unparsable, card-aware scheduling degrades to first-fit", "node", n.Name)
			util.EmitNodeWarningEvent(&n, "PPUMigLayoutMissing",
				"MIG resources exist but the ppu-mig-layout annotation is missing or unparsable; card-aware scheduling (binpack/spread/topology) degrades to first-fit",
				10*time.Minute)
		}
	}
	nodedevices := []*device.DeviceInfo{}
	index := uint(0)
	for _, entry := range entries {
		devmem := dev.specMemory(entry.spec, &n)
		var layoutDevs []LayoutDevice
		if layout != nil {
			layoutDevs = layout.bySpec[entry.spec]
		}
		group := make([]*device.DeviceInfo, 0, entry.count)
		for i := int64(0); i < entry.count; i++ {
			info := &device.DeviceInfo{
				ID:     fmt.Sprintf("%s-%s-%d", n.Name, entry.spec, i),
				Index:  index,
				Count:  1,
				Devmem: devmem,
				// 独占设备的算力百分比全量（nvidia Totalcore=100 同款约定）：
				// 供 hami_gpu_core_limit/allocated_ratio 与配额记账使用。
				Devcore:      100,
				Type:         entry.spec,
				Numa:         0,
				Health:       true,
				DeviceVendor: PPUCommonWord,
			}
			// 布局注解按声明序与 allocatable 实例序号对齐；漂移（插件
			// 尚未刷新或重切分瞬间）时多出的实例无卡归属，Fit 退化为
			// 倒序 FirstFit，不会错挂卡号。
			if i < int64(len(layoutDevs)) {
				ld := layoutDevs[i]
				info.Numa = ld.Numa
				info.CustomInfo = map[string]any{
					CustomInfoCard:     ld.Card,
					CustomInfoDeviceID: ld.ID,
				}
			}
			group = append(group, info)
			index++
		}
		nodedevices = append(nodedevices, group...)
	}
	for _, info := range nodedevices {
		klog.V(4).InfoS("Registered ppu device", "node", n.Name, "id", info.ID, "type", info.Type, "devmem", info.Devmem)
	}
	return nodedevices, nil
}

// specMemory returns a spec's memory in MiB for accounting only; it does not
// gate scheduling. MIG specs carry their memory in the spec name; the whole
// card reads the node's ppu_mem label.
func (dev *PPUDevices) specMemory(spec string, n *corev1.Node) int64 {
	if m := migSpecRegex.FindStringSubmatch(spec); m != nil {
		if memGB, err := strconv.ParseInt(m[3], 10, 64); err == nil && memGB > 0 {
			return memGB * 1024
		}
		return 0
	}
	return wholeCardMemory(n)
}

// wholeCardMemory parses the node's ppu_mem label, e.g. "98304MiB". "MiB" is
// not a suffix resource.ParseQuantity accepts, so the trailing "B" is trimmed
// first. A missing or unparsable label reports 0.
func wholeCardMemory(n *corev1.Node) int64 {
	raw, ok := n.Labels[PPUMemoryLabel]
	if !ok || raw == "" {
		return 0
	}
	quantity, err := resource.ParseQuantity(strings.TrimSuffix(raw, "B"))
	if err != nil {
		klog.V(4).InfoS("failed to parse ppu memory label", "node", n.Name, "label", raw, "error", err)
		return 0
	}
	mib := quantity.Value() / (1024 * 1024)
	if mib <= 0 {
		return 0
	}
	return mib
}

// CheckHealth reports whether any PPU resource is still allocatable and
// whether the device list must be re-registered. The whole-card and MIG
// resources are summed, because a driver re-partition moves capacity between
// specs without changing the total; the "spec:count" fingerprint of every
// PPU resource detects such a re-partition.
func (dev *PPUDevices) CheckHealth(devType string, n *corev1.Node) (bool, bool) {
	total := int64(0)
	var fingerprint []string
	for name, quantity := range n.Status.Allocatable {
		spec, _, ok := dev.matchResource(string(name))
		if !ok {
			continue
		}
		count, isInteger := quantity.AsInt64()
		if !isInteger || count < 0 {
			count = 0
		}
		total += count
		fingerprint = append(fingerprint, fmt.Sprintf("%s:%d", spec, count))
	}
	// The layout annotation's UpdatedAt joins the fingerprint so an
	// annotation-only patch also re-registers. GetNodeDevices snapshots
	// CustomInfo card numbers at registration time; the annotator runs on a
	// 5-minute cycle while the device plugin enumerates every 10s, so after a
	// re-partition the allocatable fingerprint changes long before the
	// annotation arrives. Without this the stale card numbers (or none at
	// all, for a brand-new MIG spec) persist until the next allocatable
	// change (810E 64u first-cut field report: hasCardInfo=false degraded
	// scheduling to the default first-fit branch).
	if raw := n.Annotations[LayoutAnnotationKey]; raw != "" {
		var anno LayoutAnnotation
		if err := json.Unmarshal([]byte(raw), &anno); err == nil && anno.UpdatedAt != "" {
			fingerprint = append(fingerprint, "layout@"+anno.UpdatedAt)
		}
	}
	sort.Strings(fingerprint)
	return device.AllocatableHealth(devType, n.Name, total, total, strings.Join(fingerprint, ","))
}

func (dev *PPUDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd device.PodDevices) map[string]string {
	devlist, ok := pd[PPUDevice]
	if ok && len(devlist) > 0 {
		deviceStr := device.EncodePodSingleDevice(devlist)
		(*annoinput)[device.InRequestDevices[PPUDevice]] = deviceStr
		(*annoinput)[device.SupportDevices[PPUDevice]] = deviceStr
		klog.V(5).Infof("pod add notation key [%s], values is [%s]", device.InRequestDevices[PPUDevice], deviceStr)
		klog.V(5).Infof("pod add notation key [%s], values is [%s]", device.SupportDevices[PPUDevice], deviceStr)
	}
	return *annoinput
}

// ScoreNode returns a small card-packing tie-break score for this node's
// placement of the pod (higher is better). It counts how many instances the
// pod was given (N) and how many cards they span (K): packing more instances
// onto fewer cards raises the raw ratio (N-K)/(N-1) toward 1 when the request
// lands entirely on one card. Any instance without card metadata (missing
// layout annotation) or a single-instance request scores 0.
//
// The score is scaled by fragmentationScoreScale and intentionally does not
// implement PolicyNeutralScore: policy.OverrideScore must not weight it above
// the scheduler's node occupancy score, otherwise node binpack/spread would
// be overridden by card packing.
func (dev *PPUDevices) ScoreNode(node *corev1.Node, podDevices device.PodSingleDevice, previous []*device.DeviceUsage, policy string) float32 {
	total := 0
	cards := make(map[int]bool)
	for _, ctrDevs := range podDevices {
		for _, cd := range ctrDevs {
			card, ok := cd.CustomInfo[CustomInfoCard].(int)
			if !ok || card < 0 {
				return 0
			}
			cards[card] = true
			total++
		}
	}
	if total <= 1 {
		return 0
	}
	return fragmentationScoreScale * float32(total-len(cards)) / float32(total-1)
}

func (dev *PPUDevices) AddResourceUsage(pod *corev1.Pod, n *device.DeviceUsage, ctr *device.ContainerDevice) error {
	n.Used++
	// 份额累加与 nvidia 对齐：metrics 从 DeviceUsage.Usedmem/Usedcores
	// 读取分配视图（hami_gpu_memory_allocated_bytes / core_allocated_ratio）。
	n.Usedmem += ctr.Usedmem
	n.Usedcores += ctr.Usedcores
	return nil
}

func (dev *PPUDevices) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	k := request
	originReq := k.Nums
	spec := dev.requestSpec(k, pod)
	klog.InfoS("Allocating device for container request", "pod", klog.KObj(pod), "card request", k, "spec", spec)
	tmpDevs := make(map[string]device.ContainerDevices)
	reason := make(map[string]int)
	annotations := map[string]string{}
	if pod != nil {
		annotations = pod.GetAnnotations()
	}

	// Collect candidates in backward order (v2.1 semantics preserved for
	// the layout-less fallback), keeping the original rejection reasons.
	candidates := make([]fitCandidate, 0, len(devices))
	hasCardInfo := true
	for i, d := range slices.Backward(devices) {
		if !d.Health {
			reason[common.CardNotHealth]++
			klog.V(5).InfoS(common.CardNotHealth, "pod", klog.KObj(pod), "device", d.ID, "device index", i)
			continue
		}
		if d.Type != spec {
			reason[common.CardTypeMismatch]++
			klog.V(5).InfoS(common.CardTypeMismatch, "pod", klog.KObj(pod), "device", d.ID, "device type", d.Type, "requested spec", spec)
			continue
		}
		if !device.CheckUUID(annotations, d.ID, PPUUseUUID, PPUNoUseUUID, PPUCommonWord) {
			reason[common.CardUUIDMismatch]++
			klog.V(5).InfoS(common.CardUUIDMismatch, "pod", klog.KObj(pod), "device", d.ID, "current device info is:", *d)
			continue
		}
		if d.Used > 0 {
			reason[common.CardTimeSlicingExhausted]++
			klog.V(5).InfoS(common.CardTimeSlicingExhausted, "pod", klog.KObj(pod), "device", d.ID, "used", d.Used)
			continue
		}
		card := deviceCard(d)
		if card < 0 {
			hasCardInfo = false
		}
		candidates = append(candidates, fitCandidate{usage: d, card: card})
	}

	if int64(len(candidates)) < k.Nums {
		if len(candidates) > 0 {
			reason[common.AllocatedCardsInsufficientRequest] = len(candidates)
			klog.V(5).InfoS(common.AllocatedCardsInsufficientRequest, "pod", klog.KObj(pod), "request", originReq, "allocated", len(candidates))
		}
		return false, tmpDevs, common.GenReason(reason, len(devices))
	}

	gpuPolicy := util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod)

	var picked []fitCandidate
	pickedScore := 0
	branch := "default"
	switch {
	case hasCardInfo && util.PolicyContains(gpuPolicy, util.GPUSchedulerPolicyTopology):
		branch = "topology"
		picked, pickedScore = pickTopology(candidates, k.Nums, nodeInfo)
	case hasCardInfo && util.PolicyContains(gpuPolicy, util.GPUSchedulerPolicySpread):
		branch = "spread"
		var ok bool
		picked, ok = pickSpread(candidates, k.Nums)
		if !ok {
			reason[common.AllocatedCardsInsufficientRequest] = len(candidates)
			klog.V(5).InfoS(common.AllocatedCardsInsufficientRequest, "pod", klog.KObj(pod), "request", originReq, "hint", "spread needs one card per instance")
			return false, tmpDevs, common.GenReason(reason, len(devices))
		}
	case hasCardInfo:
		// Default (binpack/mutex): pack onto as few cards as possible.
		branch = "binpack"
		picked = pickBinpack(candidates, k.Nums)
	default:
		// No layout annotation: keep the v2.1 backward first-fit.
		picked = candidates[:k.Nums]
	}
	klog.InfoS("Fit dispatch", "pod", klog.KObj(pod), "branch", branch, "candidates", len(candidates), "hasCardInfo", hasCardInfo, "gpuPolicy", gpuPolicy, "nums", k.Nums, "cards", fitCandidateCards(candidates))

	// pickTopology 的贪心降级在极端候选形态下可能凑不齐；与其少分配
	// 设备记假账，不如整单失败重走。
	if int64(len(picked)) < k.Nums {
		reason[common.AllocatedCardsInsufficientRequest] = len(candidates)
		klog.V(5).InfoS(common.AllocatedCardsInsufficientRequest, "pod", klog.KObj(pod), "request", originReq, "picked", len(picked), "hint", "picked fewer instances than requested")
		return false, tmpDevs, common.GenReason(reason, len(devices))
	}
	klog.InfoS("Fit picked", "pod", klog.KObj(pod), "branch", branch, "picked", fitCandidateCards(picked), "score", pickedScore, "hint", "topology score only: single=lowest total, multi=highest pair sum, -1=annotation missing")

	for _, c := range picked {
		cd := device.ContainerDevice{
			Idx:  int(c.usage.Index),
			UUID: c.usage.ID,
			Type: spec,
			// 独占分配按设备全量记账，落到 annotation 第 3/4 段
			// （UUID,Type,Usedmem,Usedcores），恢复后供
			// hami_gpu_memory_allocated_bytes / hami_vgpu_memory_allocated_bytes
			// 与配额记账使用；0 值会让官方指标族全部显示未分配。
			Usedmem:   c.usage.Totalmem,
			Usedcores: c.usage.Totalcore,
		}
		if c.card >= 0 {
			cd.CustomInfo = map[string]any{CustomInfoCard: c.card}
		}
		tmpDevs[k.Type] = append(tmpDevs[k.Type], cd)
	}
	klog.V(4).InfoS("device allocate success", "pod", klog.KObj(pod), "allocate device", tmpDevs, "gpuPolicy", gpuPolicy)
	return true, tmpDevs, ""
}

// fitCandidateCards renders candidate cards for diagnostics.
func fitCandidateCards(candidates []fitCandidate) []string {
	cards := make([]string, 0, len(candidates))
	for _, c := range candidates {
		cards = append(cards, fmt.Sprintf("%s@%d", c.usage.ID, c.card))
	}
	return cards
}

func (dev *PPUDevices) LockNode(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(dev, p) {
		return nil
	}
	return nodelock.LockNode(n.Name, nodelock.NodeLockKey, p)
}

func (dev *PPUDevices) ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(dev, p) {
		return nil
	}
	return nodelock.ReleaseNodeLock(n.Name, nodelock.NodeLockKey, p, false)
}

// NodeCleanUp is a no-op: the vendor device plugin owns node registration and
// there is no HAMi-side handshake annotation to remove.
func (dev *PPUDevices) NodeCleanUp(nn string) error {
	return nil
}

func (dev *PPUDevices) GetResourceNames() device.ResourceNames {
	return device.ResourceNames{
		ResourceCountName: dev.resourceCountName,
	}
}
