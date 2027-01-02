/*
Copyright 2024 The HAMi Authors.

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

package mthreads

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
)

type MthreadsDevices struct {
}

const (
	MthreadsGPUDevice       = "Mthreads"
	MthreadsGPUCommonWord   = "Mthreads"
	MthreadsDeviceSelection = "mthreads.com/gpu-index"
	// MthreadsUseUUID annotation specifies a comma-separated list of Mthreads UUIDs to use.
	MthreadsUseUUID = "mthreads.ai/use-gpuuuid"
	// MthreadsNoUseUUID annotation specifies a comma-separated list of Mthreads UUIDs to exclude.
	MthreadsNoUseUUID        = "mthreads.ai/nouse-gpuuuid"
	MthreadsAssignedGPUIndex = "mthreads.com/gpu-index"
	// MthreadsWholeGPUResource is the vendor whole-card resource advertised
	// by the Moore Threads device plugin for GPUs NOT carved into sGPU
	// slices. Requests for it are delivered by the vendor stack directly
	// (outside HAMi scheduling) and must not be mixed with slice requests.
	MthreadsWholeGPUResource = "mthreads.com/gpu"
	MthreadsAssignedNode     = "mthreads.com/predicate-node"
	MthreadsPredicateTime    = "mthreads.com/predicate-time"
	coresPerMthreadsGPU      = 16
	// defaultMemoryPerMthreadsGPU is the memory units per card for the MTT
	// S4000 (96 x 512MiB = 48GiB). It seeds the accepted-request set when no
	// card models are configured; other cards (e.g. S5000 with 80GiB = 160
	// units) are declared via device-config `mthreads.memoryPerCard`.
	defaultMemoryPerMthreadsGPU = 96
	// MemoryFactor converts the vmemory unit used in the pod spec into the MiB
	// HAMi accounts internally. One mthreads vmemory unit is 512 MiB.
	MemoryFactor = 512
)

// The resource names come from the device configuration; InitMthreadsDevice sets them.
var (
	MthreadsResourceCount  = "mthreads.com/vgpu"
	MthreadsResourceMemory = "mthreads.com/sgpu-memory"
	MthreadsResourceCores  = "mthreads.com/sgpu-core"
	legalMemoryslices      = buildLegalMemorySlices(defaultMemoryPerMthreadsGPU)
)

// buildLegalMemorySlices returns the valid per-slice memory unit requests:
// powers of two starting at 2, always ending with the full-card capacity.
// For 96 this yields [2 4 8 16 32 64 96], matching the historical list.
// The doubling stops before it could overflow int64, so absurd capacities
// cannot hang scheduler initialization.
func buildLegalMemorySlices(memoryPerCard int64) []int64 {
	if memoryPerCard < 2 {
		return []int64{memoryPerCard}
	}
	out := make([]int64, 0, 12)
	for v := int64(2); v < memoryPerCard; v *= 2 {
		out = append(out, v)
		if v > math.MaxInt64/2 {
			break // doubling again would overflow
		}
	}
	out = append(out, memoryPerCard)
	return out
}

// buildLegalMemorySliceUnion returns the sorted, deduplicated union of the
// valid per-slice memory requests across every configured card capacity.
// Admission runs before a node is chosen, so on a mixed S4000/S5000 cluster a
// request must be accepted if it is valid on any of the card models present;
// the scheduler then enforces the real per-card size of the node it selects.
func buildLegalMemorySliceUnion(capacities []int64) []int64 {
	seen := map[int64]bool{}
	out := []int64{}
	for _, capacity := range capacities {
		if capacity <= 0 {
			continue
		}
		for _, v := range buildLegalMemorySlices(capacity) {
			if !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	if len(out) == 0 {
		return buildLegalMemorySlices(defaultMemoryPerMthreadsGPU)
	}
	slices.Sort(out)
	return out
}

type MthreadsConfig struct {
	ResourceCountName  string `yaml:"resourceCountName"`
	ResourceMemoryName string `yaml:"resourceMemoryName"`
	ResourceCoreName   string `yaml:"resourceCoreName"`
	// MemoryPerCard lists the per-card memory capacities (in 512MiB units) of
	// the card models present in the cluster, e.g. [96, 160] for a mixed
	// S4000/S5000 fleet. It only affects which explicit sgpu-memory requests
	// admission accepts; pods that omit memory get the selected node's real
	// per-card size from the scheduler. Defaults to [96] (MTT S4000, 48GiB)
	// when unset.
	MemoryPerCard []int64 `yaml:"memoryPerCard"`
}

func InitMthreadsDevice(config MthreadsConfig) *MthreadsDevices {
	MthreadsResourceCount = config.ResourceCountName
	MthreadsResourceCores = config.ResourceCoreName
	MthreadsResourceMemory = config.ResourceMemoryName
	// Rebuild from the configured capacities on every call so re-initialization
	// with an unset MemoryPerCard does not inherit a previous override.
	capacities := config.MemoryPerCard
	if len(capacities) == 0 {
		capacities = []int64{defaultMemoryPerMthreadsGPU}
	}
	legalMemoryslices = buildLegalMemorySliceUnion(capacities)
	_, ok := device.InRequestDevices[MthreadsGPUDevice]
	if !ok {
		device.InRequestDevices[MthreadsGPUDevice] = "hami.io/mthreads-vgpu-devices-to-allocate"
		device.SupportDevices[MthreadsGPUDevice] = "hami.io/mthreads-vgpu-devices-allocated"
	}
	return &MthreadsDevices{}
}

func (dev *MthreadsDevices) CommonWord() string {
	return MthreadsGPUCommonWord
}

func (dev *MthreadsDevices) MutateAdmission(ctr *corev1.Container, p *corev1.Pod) (bool, error) {
	// Reject pods that mix whole-card and slice delivery: the whole-card
	// resource is allocated by the vendor device plugin outside HAMi's
	// accounting, so combining both would silently overcommit the node.
	// The check aggregates Limits and Requests: splitting whole-card and
	// slice resources across the two lists must not bypass it.
	contains := func(rl corev1.ResourceList, names ...string) bool {
		if rl == nil {
			return false
		}
		for _, n := range names {
			if quantity, ok := rl[corev1.ResourceName(n)]; ok && quantity.Sign() > 0 {
				return true
			}
		}
		return false
	}
	hasWhole := contains(ctr.Resources.Limits, MthreadsWholeGPUResource) || contains(ctr.Resources.Requests, MthreadsWholeGPUResource)
	hasSlice := contains(ctr.Resources.Limits, MthreadsResourceCount, MthreadsResourceMemory, MthreadsResourceCores) ||
		contains(ctr.Resources.Requests, MthreadsResourceCount, MthreadsResourceMemory, MthreadsResourceCores)
	if hasWhole && hasSlice {
		return true, fmt.Errorf("cannot mix %s (whole card, delivered outside HAMi) with %s/%s/%s (sGPU slices) in the same container",
			MthreadsWholeGPUResource, MthreadsResourceCount, MthreadsResourceMemory, MthreadsResourceCores)
	}
	if hasWhole {
		for _, list := range []corev1.ResourceList{ctr.Resources.Limits, ctr.Resources.Requests} {
			for _, name := range []string{MthreadsResourceCount, MthreadsResourceMemory, MthreadsResourceCores} {
				if quantity, exists := list[corev1.ResourceName(name)]; exists && quantity.Sign() == 0 {
					delete(list, corev1.ResourceName(name))
				}
			}
		}
	}
	count, ok := ctr.Resources.Limits[corev1.ResourceName(MthreadsResourceCount)]
	if !ok {
		count, ok = ctr.Resources.Requests[corev1.ResourceName(MthreadsResourceCount)]
	}
	if ok {
		// An explicit zero count with no slice memory or cores asks for no
		// device, which is how GenerateResourceRequests reads it too. Denying
		// it would reject every pod that templates its count down to 0.
		if count.Sign() == 0 && !hasSlice {
			return true, nil
		}
		if count.Value() <= 0 {
			return false, fmt.Errorf("%s must be greater than 0", MthreadsResourceCount)
		}
		// Kubelet checks device health even for a zero-valued limit.
		for _, list := range []corev1.ResourceList{ctr.Resources.Limits, ctr.Resources.Requests} {
			if quantity, exists := list[corev1.ResourceName(MthreadsWholeGPUResource)]; exists && quantity.Sign() == 0 {
				delete(list, corev1.ResourceName(MthreadsWholeGPUResource))
			}
		}
		if ctr.Resources.Limits == nil {
			ctr.Resources.Limits = corev1.ResourceList{}
		}
		// An extended resource needs equal requests and limits, and the API
		// server's defaulting does not overwrite a request that the pod
		// already carries, so keep an existing core request in sync with the
		// rewritten limit.
		setCores := func(value int64) {
			coreName := corev1.ResourceName(MthreadsResourceCores)
			cores := *resource.NewQuantity(value, resource.DecimalSI)
			ctr.Resources.Limits[coreName] = cores
			if _, exists := ctr.Resources.Requests[coreName]; exists {
				ctr.Resources.Requests[coreName] = cores
			}
		}
		if count.Value() > 1 {
			// Pin every requested slice to a full card's cores, but leave memory
			// unset so the scheduler derives it from the selected node's real
			// per-card capacity. Injecting a fixed unit count here would be
			// wrong on a node whose card differs from the configured default.
			setCores(count.Value() * coresPerMthreadsGPU)
			if p.Annotations == nil {
				p.Annotations = make(map[string]string)
			}
			p.Annotations["mthreads.com/request-gpu-num"] = fmt.Sprint(count.Value())
			return ok, nil
		}
		mem, memok := ctr.Resources.Limits[corev1.ResourceName(MthreadsResourceMemory)]
		// A memory amount of 0 is unset, as in GenerateResourceRequests.
		if !memok || mem.IsZero() {
			setCores(count.Value() * coresPerMthreadsGPU)
		} else {
			memnum, _ := mem.AsInt64()
			found := slices.Contains(legalMemoryslices, memnum)
			if !found {
				return true, fmt.Errorf("sGPU memory request value is invalid, valid values are %v", legalMemoryslices)
			}
		}
	}
	return ok, nil
}

// SGPUCoresLabel is written by the vendor toolkit/GFD on nodes with
// sgpu-enabled cards and lists the physical card ids that are sliced,
// e.g. "0-2-3" for cards 0, 2 and 3.
const SGPUCoresLabel = "mthreads.com/sgpu.cores"

// parseSGPUCoresLabel parses the vendor card-id list label. Accepts '-'
// or ',' separators, deduplicates and drops unparsable or out-of-range
// entries while preserving the first-seen order. Ids are parsed as unsigned
// 32-bit values, so the result fits DeviceInfo.Index (a uint) with no
// sign-changing or narrowing conversion.
func parseSGPUCoresLabel(raw string) []uint {
	seen := map[uint]bool{}
	var ids []uint
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == '-' || r == ',' }) {
		parsed, err := strconv.ParseUint(strings.TrimSpace(part), 10, 32)
		if err != nil {
			continue
		}
		id := uint(parsed)
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

func (dev *MthreadsDevices) GetNodeDevices(n corev1.Node) ([]*device.DeviceInfo, error) {
	nodedevices := []*device.DeviceInfo{}
	cores, ok := n.Status.Capacity.Name(corev1.ResourceName(MthreadsResourceCores), resource.DecimalSI).AsInt64()
	if !ok || cores == 0 {
		return []*device.DeviceInfo{}, fmt.Errorf("device not found %s", MthreadsResourceCores)
	}
	memoryTotal, _ := n.Status.Capacity.Name(corev1.ResourceName(MthreadsResourceMemory), resource.DecimalSI).AsInt64()

	// Prefer the vendor label listing the physical card ids: with a
	// non-contiguous sgpu_km binding (gpu_ids=0,2,3) the card numbers are
	// NOT 0..N-1, and the scheduler-selected card index is consumed by the
	// vendor stack as a physical card id. Synthesizing 0..N-1 would make
	// HAMi bind containers to the wrong physical card.
	var cardIDs []uint
	if raw := n.Labels[SGPUCoresLabel]; raw != "" {
		// Label path: strict — a listed card set whose capacity does not
		// add up is a config contradiction worth surfacing.
		cardIDs = parseSGPUCoresLabel(raw)
		if int64(len(cardIDs))*coresPerMthreadsGPU != cores {
			return []*device.DeviceInfo{}, fmt.Errorf("sgpu capacity mismatch on %s: %s=%d units is not %d x %d per card (label %s=%q)",
				n.Name, MthreadsResourceCores, cores, len(cardIDs), coresPerMthreadsGPU, SGPUCoresLabel, raw)
		}
	} else {
		// Fallback: contiguous derivation (upstream behavior).
		for i := uint(0); int64(i)*coresPerMthreadsGPU < cores; i++ {
			cardIDs = append(cardIDs, i)
		}
	}
	devmemPerCard := memoryTotal * MemoryFactor * coresPerMthreadsGPU / cores

	for _, cardID := range cardIDs {
		nodedevices = append(nodedevices, &device.DeviceInfo{
			Index:        cardID,
			ID:           n.Name + "-mthreads-" + strconv.FormatUint(uint64(cardID), 10),
			Count:        100,
			Devmem:       devmemPerCard,
			Devcore:      coresPerMthreadsGPU,
			Type:         MthreadsGPUDevice,
			Numa:         0,
			Health:       true,
			DeviceVendor: MthreadsGPUCommonWord,
		})
	}
	return nodedevices, nil
}

func (dev *MthreadsDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd device.PodDevices) map[string]string {
	devlist, ok := pd[MthreadsGPUDevice]
	if ok && len(devlist) > 0 {
		(*annoinput)[device.SupportDevices[MthreadsGPUDevice]] = device.EncodePodSingleDevice(devlist)
		for _, dp := range devlist {
			if len(dp) > 0 {
				value := ""
				for _, val := range dp {
					value = value + fmt.Sprint(val.Idx) + ","
				}
				if len(value) > 0 {
					(*annoinput)[MthreadsAssignedGPUIndex] = strings.TrimRight(value, ",")
					//(*annoinput)[MthreadsAssignedNode]=
					tmp := strconv.FormatInt(time.Now().UnixNano(), 10)
					(*annoinput)[MthreadsPredicateTime] = tmp
					(*annoinput)[MthreadsAssignedNode] = (*annoinput)[util.AssignedNodeAnnotations]
				}
			}
		}
	}
	klog.Infoln("annoinput", (*annoinput))
	return *annoinput
}

func (dev *MthreadsDevices) LockNode(n *corev1.Node, p *corev1.Pod) error {
	return nil
}

func (dev *MthreadsDevices) ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error {
	return nil
}

func (dev *MthreadsDevices) NodeCleanUp(nn string) error {
	return nil
}

func (dev *MthreadsDevices) checkType(annos map[string]string, d device.DeviceUsage, n device.ContainerDeviceRequest) (bool, bool, bool) {
	if strings.Compare(n.Type, MthreadsGPUDevice) == 0 {
		return true, true, false
	}
	return false, false, false
}

func (dev *MthreadsDevices) CheckHealth(devType string, n *corev1.Node) (bool, bool) {
	if n == nil {
		return false, false
	}
	// Cards are derived from the core resource, which is what the plugin publishes.
	coreQty := n.Status.Allocatable[corev1.ResourceName(MthreadsResourceCores)]
	memQty := n.Status.Capacity[corev1.ResourceName(MthreadsResourceMemory)]
	capacityQty := n.Status.Capacity[corev1.ResourceName(MthreadsResourceCores)]
	cores := coreQty.Value()
	mem := memQty.Value()
	capacityCores := capacityQty.Value()
	cards := int64(0)
	if cores > 0 {
		cards = (cores + coresPerMthreadsGPU - 1) / coresPerMthreadsGPU
	}
	label := ""
	if n.Labels != nil {
		label = n.Labels[SGPUCoresLabel]
	}
	return device.AllocatableHealth(devType, n.Name, cores, cards, fmt.Sprintf("%s\n%d\n%d", label, mem, capacityCores))
}

func (dev *MthreadsDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	klog.Info("Start to count mthreads devices for container ", ctr.Name)
	mthreadsResourceCount := corev1.ResourceName(MthreadsResourceCount)
	mthreadsResourceMem := corev1.ResourceName(MthreadsResourceMemory)
	mthreadsResourceCores := corev1.ResourceName(MthreadsResourceCores)
	v, ok := ctr.Resources.Limits[mthreadsResourceCount]
	if !ok {
		v, ok = ctr.Resources.Requests[mthreadsResourceCount]
	}
	if ok {
		if n, ok := v.AsInt64(); ok {
			klog.InfoS("Detected mthreads device request",
				"container", ctr.Name,
				"deviceCount", n)
			if n == 0 {
				// An explicit zero count means no device is requested,
				// not an invalid request. See the nvidia backend.
				return device.ContainerDeviceRequest{}, nil
			}
			if n < 0 {
				return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "mthreads", Reason: fmt.Sprintf("device count %d is out of range", n)}
			}
			memnum := 0
			mem, ok := ctr.Resources.Limits[mthreadsResourceMem]
			if !ok {
				mem, ok = ctr.Resources.Requests[mthreadsResourceMem]
			}
			if ok {
				memnums, parsed := mem.AsInt64()
				if !parsed || memnums < 0 || memnums > math.MaxInt64/int64(MemoryFactor) {
					klog.ErrorS(nil, "mthreads memory request is not a non-negative integer or overflows after applying the memory factor",
						"container", ctr.Name)
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "mthreads", Reason: fmt.Sprintf("memory request %s is not a non-negative integer or overflows after applying the memory factor", mem.String())}
				}
				memnum = int(memnums) * MemoryFactor
				klog.InfoS("Memory allocation calculated",
					"container", ctr.Name,
					"requestedMem", memnums,
					"allocatedMem", memnum)
			}
			corenum := int64(0)
			core, ok := ctr.Resources.Limits[mthreadsResourceCores]
			if !ok {
				core, ok = ctr.Resources.Requests[mthreadsResourceCores]
			}
			if ok {
				corenums, ok := core.AsInt64()
				if !ok || corenums < 0 {
					klog.ErrorS(nil, "mthreads core request is not a non-negative integer", "container", ctr.Name, "request", core.String())
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "mthreads", Reason: fmt.Sprintf("core request %s is not a non-negative integer", core.String())}
				}
				// Coresreq is a per card value. With more than one device the
				// limit held here is always a total across the cards, never a
				// per card value, because MutateAdmission overwrites the core
				// limit with count*coresPerMthreadsGPU (16) whenever count > 1.
				// So the total is divided back unconditionally.
				//
				// This deliberately does not copy the iluvatar backend's
				// "corenums > 100 && n > 1" gate. That gate works there because
				// iluvatar writes count*100, so every multi card total exceeds
				// 100. Here a total is count*16, which for 2 to 6 cards is 32 to
				// 96, all at or below 100, so gating on > 100 would leave those
				// totals undivided and report 16 times too many cores per card.
				// The per card limit, the 16 cores of a card that Fit compares
				// against, is still enforced, just after the division.
				if n > 1 {
					if corenums%n != 0 {
						klog.ErrorS(nil, "mthreads core request does not divide evenly across the requested devices", "container", ctr.Name, "request", core.String(), "devices", n)
						return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "mthreads", Reason: fmt.Sprintf("core request %d does not divide evenly across %d devices", corenums, n)}
					}
					corenums /= n
				}
				if corenums > coresPerMthreadsGPU {
					klog.ErrorS(nil, "mthreads core request exceeds the per card limit", "container", ctr.Name, "request", core.String())
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "mthreads", Reason: fmt.Sprintf("core request %d exceeds the per card limit of %d", corenums, coresPerMthreadsGPU)}
				}
				corenum = corenums
			}

			mempnum := 0
			if memnum == 0 {
				mempnum = 100
			}

			return device.ContainerDeviceRequest{
				Nums:             n,
				Type:             MthreadsGPUDevice,
				Memreq:           int64(memnum) / n,
				MemPercentagereq: int64(mempnum),
				Coresreq:         corenum,
			}, nil
		}
		// A quantity the apiserver accepts as an integer can still be too
		// large for int64 (1Ei, 1e19). Falling through would report the
		// container as device-less, which is the fail-open this change
		// exists to remove.
		klog.ErrorS(nil, "mthreads device count request is not a plain integer", "container", ctr.Name, "request", v.String())
		return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "mthreads", Reason: fmt.Sprintf("device count %s is not a plain integer", v.String())}
	}
	return device.ContainerDeviceRequest{}, nil
}

func (dev *MthreadsDevices) customFilterRule(allocated *device.PodDevices, request device.ContainerDeviceRequest, toAllocate device.ContainerDevices, device *device.DeviceUsage) bool {
	for _, ctrs := range (*allocated)[device.Type] {
		for _, ctrdev := range ctrs {
			if strings.Compare(ctrdev.UUID, device.ID) != 0 {
				klog.InfoS("Mthreads needs all devices on a device", "used", ctrdev.UUID, "allocating", device.ID)
				return false
			}
		}
	}
	return true
}

// podHoldsCard reports whether an earlier container of the pod holds a card.
func podHoldsCard(allocated *device.PodDevices) bool {
	if allocated == nil {
		return false
	}
	for _, ctrdevs := range (*allocated)[MthreadsGPUDevice] {
		if len(ctrdevs) > 0 {
			return true
		}
	}
	return false
}

// podDemandOn returns the most memory, cores and slots the pod holds at once on
// its one card dev. Sidecars keep theirs while the later containers run, an
// ordinary init container gives them back. alone is set when a container asks
// for all cores. ok is false when a container asks for more than one card,
// since such a pod cannot share one card.
func (mth *MthreadsDevices) podDemandOn(pod *corev1.Pod, dev *device.DeviceUsage) (peakMem, peakCores, peakSlots int64, alone, ok bool) {
	if pod == nil {
		return 0, 0, 0, false, false
	}
	var runMem, runCores, runSlots int64
	for i, ctr := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		req, err := mth.GenerateResourceRequests(&ctr)
		if err != nil || req.Nums == 0 {
			continue
		}
		if req.Nums > 1 {
			return 0, 0, 0, false, false
		}
		alone = alone || req.Coresreq == dev.Totalcore
		mem := req.Memreq
		if req.MemPercentagereq != 101 && req.Memreq == 0 {
			mem = dev.Totalmem * req.MemPercentagereq / 100
		}
		if runMem > math.MaxInt64-mem || runCores > math.MaxInt64-req.Coresreq {
			return 0, 0, 0, false, false
		}
		peakMem = max(peakMem, runMem+mem)
		peakCores = max(peakCores, runCores+req.Coresreq)
		peakSlots = max(peakSlots, runSlots+1)
		if i >= len(pod.Spec.InitContainers) || util.IsSidecarContainer(&ctr) {
			runMem += mem
			runCores += req.Coresreq
			runSlots++
		}
	}
	return peakMem, peakCores, peakSlots, alone, true
}

func (dev *MthreadsDevices) ScoreNode(node *corev1.Node, podDevices device.PodSingleDevice, previous []*device.DeviceUsage, policy string) float32 {
	return 0
}

func (dev *MthreadsDevices) AddResourceUsage(pod *corev1.Pod, n *device.DeviceUsage, ctr *device.ContainerDevice) error {
	n.Used++
	n.Usedcores += ctr.Usedcores
	n.Usedmem += ctr.Usedmem
	return nil
}

func (mth *MthreadsDevices) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	k := request
	originReq := k.Nums
	prevnuma := -1
	klog.InfoS("Allocating device for container request", "pod", klog.KObj(pod), "card request", k)
	var tmpDevs map[string]device.ContainerDevices
	tmpDevs = make(map[string]device.ContainerDevices)
	reason := make(map[string]int)
	if k.Coresreq > 100 || k.Coresreq < 0 {
		klog.ErrorS(nil, "core limit out of range (must be 0-100)", "pod", klog.KObj(pod), "coresreq", k.Coresreq)
		return false, tmpDevs, "core limit out of range"
	}
	isMutex := util.PolicyContains(util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod), util.GPUSchedulerPolicyMutex)
	// Every container of the pod goes on one card (see customFilterRule). A
	// later container goes on the card an earlier one holds, and the first
	// one has to pick a card with room for the whole pod.
	pinned := podHoldsCard(allocated)
	for i, v := range slices.Backward(devices) {
		dev := v
		klog.V(4).InfoS("scoring pod", "pod", klog.KObj(pod), "device", dev.ID, "Memreq", k.Memreq, "MemPercentagereq", k.MemPercentagereq, "Coresreq", k.Coresreq, "Nums", k.Nums, "device index", i)
		if !dev.Health {
			reason[common.CardNotHealth]++
			klog.V(5).InfoS(common.CardNotHealth, "pod", klog.KObj(pod), "device", dev.ID, "health", dev.Health)
			continue
		}
		klog.V(3).InfoS("Type check", "device", dev.Type, "req", k.Type)
		if !strings.Contains(dev.Type, k.Type) {
			reason[common.CardTypeMismatch]++
			continue
		}

		_, found, numa := mth.checkType(pod.GetAnnotations(), *dev, k)
		if !found {
			reason[common.CardTypeMismatch]++
			klog.V(5).InfoS(common.CardTypeMismatch, "pod", klog.KObj(pod), "device", dev.ID, dev.Type, k.Type)
			continue
		}
		if numa && prevnuma != dev.Numa {
			if k.Nums != originReq {
				reason[common.NumaNotFit] += len(tmpDevs[k.Type])
				klog.V(5).InfoS(common.NumaNotFit, "pod", klog.KObj(pod), "device", dev.ID, "k.nums", k.Nums, "numa", numa, "prevnuma", prevnuma, "device numa", dev.Numa)
			}
			k.Nums = originReq
			prevnuma = dev.Numa
			tmpDevs = make(map[string]device.ContainerDevices)
		}
		if !device.CheckUUID(pod.GetAnnotations(), dev.ID, MthreadsUseUUID, MthreadsNoUseUUID, mth.CommonWord()) {
			reason[common.CardUUIDMismatch]++
			klog.V(5).InfoS(common.CardUUIDMismatch, "pod", klog.KObj(pod), "device", dev.ID, "current device info is:", *dev)
			continue
		}

		memreq := int64(0)
		if dev.Count <= dev.Used {
			reason[common.CardTimeSlicingExhausted]++
			klog.V(5).InfoS(common.CardTimeSlicingExhausted, "pod", klog.KObj(pod), "device", dev.ID, "count", dev.Count, "used", dev.Used)
			continue
		}
		// The pod's own earlier containers do not make its card used.
		if isMutex && !pinned && dev.Used > 0 {
			reason[common.ExclusiveDeviceAllocateConflict]++
			klog.V(5).InfoS(common.ExclusiveDeviceAllocateConflict, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "used", dev.Used)
			continue
		}
		if k.Memreq > 0 {
			memreq = k.Memreq
		}
		if k.MemPercentagereq != 101 && k.Memreq == 0 {
			//This incurs an issue
			memreq = dev.Totalmem * k.MemPercentagereq / 100
		}
		if originReq > 1 {
			// Cards are not shared for a request of more than one: admission
			// gives each card all of its cores. Charge the whole card, also
			// when the pod declares less memory, so it counts against quota.
			// A pod that declares more than the card has still does not fit.
			memreq = max(memreq, dev.Totalmem)
		}
		if !device.FitPodQuota(pod, allocated, MthreadsGPUDevice, tmpDevs[MthreadsGPUDevice], device.ContainerDevice{
			UUID: dev.ID, Type: MthreadsGPUDevice, Usedmem: memreq, Usedcores: k.Coresreq,
		}) {
			reason[common.ResourceQuotaNotFit]++
			klog.V(3).InfoS(common.ResourceQuotaNotFit, "pod", klog.KObj(pod), "memreq", memreq, "coresreq", k.Coresreq)
			continue
		}
		if dev.Totalmem-dev.Usedmem < memreq {
			reason[common.CardInsufficientMemory]++
			klog.V(5).InfoS(common.CardInsufficientMemory, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total memory", dev.Totalmem, "device used memory", dev.Usedmem, "request memory", memreq)
			continue
		}
		if dev.Totalcore-dev.Usedcores < k.Coresreq {
			reason[common.CardInsufficientCore]++
			klog.V(5).InfoS(common.CardInsufficientCore, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total core", dev.Totalcore, "device used core", dev.Usedcores, "request cores", k.Coresreq)
			continue
		}
		alone := k.Coresreq == dev.Totalcore
		if !pinned {
			if podMem, podCores, podSlots, podAlone, ok := mth.podDemandOn(pod, dev); ok {
				alone = alone || podAlone
				if dev.Count-dev.Used < podSlots {
					reason[common.CardTimeSlicingExhausted]++
					klog.V(5).InfoS(common.CardTimeSlicingExhausted, "pod", klog.KObj(pod), "device", dev.ID, "count", dev.Count, "used", dev.Used, "pod containers", podSlots)
					continue
				}
				if dev.Totalmem-dev.Usedmem < podMem {
					reason[common.CardInsufficientMemory]++
					klog.V(5).InfoS(common.CardInsufficientMemory, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total memory", dev.Totalmem, "device used memory", dev.Usedmem, "pod memory", podMem)
					continue
				}
				if dev.Totalcore-dev.Usedcores < podCores {
					reason[common.CardInsufficientCore]++
					klog.V(5).InfoS(common.CardInsufficientCore, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total core", dev.Totalcore, "device used core", dev.Usedcores, "pod cores", podCores)
					continue
				}
			}
		}
		// Requesting all cores on the card requires exclusive access. The pod's
		// first container has checked this for its later ones.
		if dev.Totalcore != 0 && alone && !pinned && dev.Used > 0 {
			reason[common.ExclusiveDeviceAllocateConflict]++
			klog.V(5).InfoS(common.ExclusiveDeviceAllocateConflict, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "used", dev.Used)
			continue
		}
		// You can't allocate core=0 job to an already full GPU
		if dev.Totalcore != 0 && !pinned && dev.Usedcores == dev.Totalcore && k.Coresreq == 0 {
			reason[common.CardComputeUnitsExhausted]++
			klog.V(5).InfoS(common.CardComputeUnitsExhausted, "pod", klog.KObj(pod), "device", dev.ID, "device index", i)
			continue
		}

		if !mth.customFilterRule(allocated, request, tmpDevs[k.Type], dev) {
			reason[common.CardNotFoundCustomFilterRule]++
			klog.V(5).InfoS(common.CardNotFoundCustomFilterRule, "pod", klog.KObj(pod), "device", dev.ID, "device index", i)
			continue
		}

		if k.Nums > 0 {
			klog.V(5).InfoS("find fit device", "pod", klog.KObj(pod), "device", dev.ID)
			k.Nums--
			tmpDevs[k.Type] = append(tmpDevs[k.Type], device.ContainerDevice{
				Idx:       int(dev.Index),
				UUID:      dev.ID,
				Type:      k.Type,
				Usedmem:   memreq,
				Usedcores: k.Coresreq,
			})
		}
		if k.Nums == 0 {
			klog.V(4).InfoS("device allocate success", "pod", klog.KObj(pod), "allocate device", tmpDevs)
			return true, tmpDevs, ""
		}
	}
	if len(tmpDevs[k.Type]) > 0 {
		reason[common.AllocatedCardsInsufficientRequest] = len(tmpDevs[k.Type])
		klog.V(5).InfoS(common.AllocatedCardsInsufficientRequest, "pod", klog.KObj(pod), "request", originReq, "allocated", len(tmpDevs[k.Type]))
	}
	return false, tmpDevs, common.GenReason(reason, len(devices))
}

func (dev *MthreadsDevices) GetResourceNames() device.ResourceNames {
	return device.ResourceNames{
		ResourceCountName:  MthreadsResourceCount,
		ResourceMemoryName: MthreadsResourceMemory,
		ResourceCoreName:   MthreadsResourceCores,
		MemoryFactor:       MemoryFactor,
	}
}
