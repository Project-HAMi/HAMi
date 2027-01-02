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

package scheduler

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	appslisters "k8s.io/client-go/listers/apps/v1"
	resourcehelper "k8s.io/component-helpers/resource"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	schedulerpolicy "github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// superpodContext holds the superpod constraints resolved for one scheduling
// attempt. A nil context means the superpod policy is inactive for this pod.
type superpodContext struct {
	// TaskID is the hami.io/taskid label value identifying the task.
	TaskID string
	// TaskAnchored reports whether at least one pod of the task has landed on a
	// superpod node. It is the single source of truth for the filter and
	// rack-boost stages.
	TaskAnchored bool
	// Superpods holds every superpod where the task's pods already run.
	// Empty means no pod has landed on a superpod node yet (not anchored).
	Superpods map[string]struct{}
	// PreferredRacks holds every rack where the task's pods already run,
	// used to boost same-rack nodes in anchored mode.
	PreferredRacks map[string]struct{}
	// RackFittingPods maps each superpod to the number of copies of the
	// current pod that fit in each rack, for first-pod rack preference.
	RackFittingPods map[string]map[string]int64

	// podRequest is the current pod's single-pod device request, resolved
	// during the filter stage.
	podRequest int64
	// totalPods is the whole task's admitted pod-count total, resolved during the
	// filter stage. It is either the recorded admitted total or the task's
	// resolved total request.
	totalPods int64
	// AdmittedTotal is the pod-count total already recorded for this task by a
	// previous superpod admission. Zero means no recorded admission exists.
	AdmittedTotal int64
	// AnchoredPlacedPods is the number of other task pods that hold devices in
	// anchored superpods, used to validate remaining demand on join.
	AnchoredPlacedPods int64
	// demandPods is the number of pod copies that must fit in the target
	// superpod during this filter pass (remaining demand).
	demandPods int64
	// superpodCapacities maps each candidate superpod to its number of fitting
	// copies of the current pod, populated during the filter stage.
	superpodCapacities map[string]int64
}

// differentContainerDeviceRequests reports whether device-using containers
// request different amounts. Containers with no device request need no GPU
// placement and do not make an otherwise homogeneous request heterogeneous.
func differentContainerDeviceRequests(requests device.PodDeviceRequests) bool {
	var first device.ContainerDeviceRequests
	var firstCount int
	for _, container := range requests {
		active := 0
		for typ, request := range container {
			if request.Nums <= 0 {
				continue
			}
			active++
			if first != nil {
				previous, ok := first[typ]
				if !ok || previous != request {
					return true
				}
			}
		}
		if active == 0 {
			continue
		}
		if first == nil {
			first, firstCount = container, active
		} else if firstCount != active {
			return true
		}
	}
	return false
}

// prepareSuperpodContext resolves the superpod constraints for task. Returns
// nil unless the superpod node-scheduler policy is active and the pod carries
// a hami.io/taskid label.
func (s *Scheduler) prepareSuperpodContext(task *corev1.Pod, userNodePolicy string) *superpodContext {
	if !util.PolicyContains(userNodePolicy, util.NodeSchedulerPolicySuperpod) {
		return nil
	}

	taskid, ok := task.Labels[util.TaskIDLabel]
	if !ok || taskid == "" {
		klog.V(4).InfoS("Superpod policy skipped: pod has no taskid label", "pod", klog.KObj(task))
		return nil
	}

	ctx := &superpodContext{
		TaskID:          taskid,
		Superpods:       make(map[string]struct{}),
		PreferredRacks:  make(map[string]struct{}),
		RackFittingPods: make(map[string]map[string]int64),
	}
	selector := labels.SelectorFromSet(labels.Set{util.TaskIDLabel: taskid})
	pods, err := s.podLister.Pods(task.Namespace).List(selector)
	if err != nil {
		// Degrade to the plain node policy instead of failing the pod.
		klog.ErrorS(err, "Superpod context: failed to list task pods, skipping superpod convergence",
			"pod", klog.KObj(task), "taskid", taskid)
		return nil
	}
	for _, p := range pods {
		// Filter records an allocation in PodManager before patching the
		// assigned-node annotation. Prefer that reservation to close the window
		// where neither the informer nor the pod object shows the assignment.
		nodeName := ""
		// The cached copy carries the annotations Filter wrote, the informer
		// copy may not have them yet.
		admitted, holdsDevices := p, false
		if s.podManager != nil {
			if podInfo, ok := s.podManager.GetPod(p); ok {
				nodeName = podInfo.NodeID
				if podInfo.Pod != nil {
					admitted = podInfo.Pod
				}
				holdsDevices = hasDevices(podInfo.Devices)
			}
		}
		if nodeName == "" && !s.reservationReleased(p) {
			nodeName = p.Annotations[util.AssignedNodeAnnotations]
		}
		if nodeName == "" {
			nodeName = p.Spec.NodeName
		}
		if nodeName == "" || p.UID == task.UID || util.IsPodTerminating(p) || util.IsPodInTerminatedState(p) {
			continue
		}
		node, err := s.nodeLister.Get(nodeName)
		if err != nil {
			klog.V(4).InfoS("Superpod context: node not found for task pod",
				"pod", klog.KObj(p), "node", nodeName)
			continue
		}
		if spid, ok := node.Labels[util.SuperPodIDLabel]; ok && spid != "" {
			ctx.Superpods[spid] = struct{}{}
			ctx.TaskAnchored = true
			// Count the pods that collectAnchoredTaskReservations counts.
			if holdsDevices {
				ctx.AnchoredPlacedPods++
				if total, ok := superpodAdmittedTotal(admitted); ok {
					ctx.AdmittedTotal = max(ctx.AdmittedTotal, total)
				}
			}
			if rack, ok := node.Labels[util.RackIDLabel]; ok && rack != "" {
				ctx.PreferredRacks[rack] = struct{}{}
			}
		}
	}
	klog.V(2).InfoS("Superpod context ready",
		"pod", klog.KObj(task),
		"taskid", taskid,
		"taskAnchored", ctx.TaskAnchored,
		"superpods", len(ctx.Superpods),
		"preferredRacks", len(ctx.PreferredRacks))
	return ctx
}

// applySuperpodFilter enforces the superpod node-scheduler policy in two
// stages, driven by whether the task is already anchored:
//
//   - Not anchored: reject superpods whose total fitting-pod capacity cannot
//     hold all replicas of the task, so the first pod never anchors the
//     task into a superpod too small to fit the whole task. Under binpack,
//     keep only the smallest superpod capacity that can hold the task.
//   - Anchored: reject nodes outside the task's superpods so the task stays
//     converged. The capacity check is skipped when a placed pod carries the
//     admitted total. Otherwise the task was never validated, so its remaining
//     pods must fit in the superpod it is in.
//
// In both modes, nodes without a superpodid label are rejected.
func (s *Scheduler) applySuperpodFilter(ctx *superpodContext, task *corev1.Pod, nodes *map[string]*NodeUsage, failedNodes map[string]string) error {
	if ctx == nil {
		return nil
	}
	taskAnchored := ctx.TaskAnchored
	podRequest, err := singleSuperpodPodRequest(task)
	if err != nil {
		return fmt.Errorf("failed to calculate superpod request for pod %s: %w", task.Name, err)
	}
	ctx.podRequest = podRequest

	hasRecordedTotal := ctx.AdmittedTotal > 0
	if hasRecordedTotal {
		ctx.totalPods = ctx.AdmittedTotal
	} else {
		ctx.totalPods, err = s.resolveSuperpodTotalRequest(task, ctx.podRequest)
		if err != nil {
			return fmt.Errorf("failed to resolve superpod total request for pod %s: %w", task.Name, err)
		}
	}

	needsCapacityCheck := !taskAnchored || (!hasRecordedTotal && s.podLister != nil && s.podManager != nil)
	if needsCapacityCheck && ctx.totalPods > 0 {
		ctx.demandPods = ctx.totalPods
		if taskAnchored {
			// No placed pod has a recorded total: validate remaining demand in the
			// superpod the task is already in, then record the total on success.
			ctx.demandPods = max(ctx.totalPods-ctx.AnchoredPlacedPods, 0)
		}
		if ctx.demandPods > 0 {
			candidateSuperpods := make(map[string]struct{})
			for nodeID, usage := range *nodes {
				node := s.currentNode(nodeID, usage.Node)
				spid, ok := node.Labels[util.SuperPodIDLabel]
				if !ok || spid == "" {
					continue
				}
				if taskAnchored {
					if _, inTask := ctx.Superpods[spid]; !inTask {
						continue
					}
				}
				candidateSuperpods[spid] = struct{}{}
			}
			ctx.superpodCapacities, err = s.collectSuperpodCapacities(candidateSuperpods, task)
			if err != nil {
				return fmt.Errorf("failed to collect superpod capacities: %w", err)
			}
			if err := s.validateMixedSuperpods(ctx, task, *nodes); err != nil {
				return fmt.Errorf("failed to validate superpod placement: %w", err)
			}
		}
		klog.V(4).InfoS("Superpod capacity filter",
			"taskid", ctx.TaskID,
			"taskAnchored", taskAnchored,
			"totalPods", ctx.totalPods,
			"demandPods", ctx.demandPods,
			"podRequest", ctx.podRequest)
	}

	rejected := s.rejectNodesBySuperpod(ctx, task, nodes, failedNodes)

	// Rack counting runs after rejectNodesBySuperpod so only surviving nodes
	// are counted, avoiding bias from nodes that fail the capacity check.
	if !taskAnchored {
		if err := s.collectRackFittingPods(ctx, task, nodes); err != nil {
			return fmt.Errorf("failed to count fitting pods per rack: %w", err)
		}
	}

	klog.V(2).InfoS("Superpod filter applied",
		"taskid", ctx.TaskID,
		"taskAnchored", taskAnchored,
		"superpods", len(ctx.Superpods),
		"rejectedNodes", rejected,
		"remainingNodes", len(*nodes))
	return nil
}

// validateMixedSuperpods checks the estimated capacities with backend Fit when
// the containers of the pod request different amounts. It follows the ranking
// of the estimate until a superpod holds the task. Superpods the estimate
// rejected come last.
func (s *Scheduler) validateMixedSuperpods(ctx *superpodContext, task *corev1.Pod, nodes map[string]*NodeUsage) error {
	waiting, own, err := s.waitingSuperpodSiblings(task)
	if err != nil || !differentContainerDeviceRequests(own.requests) {
		return err
	}
	// The estimate stands when the task needs cards of several backends, which
	// Fit counts one by one, or remote ones: a RemoteGPU Fit that runs out of
	// cards reads the fleet over the network.
	_, types := requestedDeviceTypes(task)
	for _, sibling := range waiting {
		maps.Copy(types, sibling.types)
	}
	if len(types) != 1 || types[remotegpu.RemoteGPUDevice] {
		return nil
	}
	anchorFits := func(spid string) bool {
		for nodeID, usage := range nodes {
			if s.currentNode(nodeID, usage.Node).Labels[util.SuperPodIDLabel] != spid {
				continue
			}
			for typ := range types {
				if countPodsByFit(usage, task, own.requests, typ, 1) > 0 {
					return true
				}
			}
		}
		return false
	}
	keepAll := ctx.TaskAnchored || schedulerpolicy.NodePolicyUsesSpread(resolveNodeSchedulerPolicy(task))
	ranks := make(map[int64]map[string]struct{})
	unchecked := make(map[string]struct{}, len(ctx.superpodCapacities))
	for spid, rank := range ctx.superpodCapacities {
		if rank < ctx.demandPods {
			rank = math.MaxInt64
		} else if keepAll {
			rank = ctx.demandPods
		}
		if ranks[rank] == nil {
			ranks[rank] = make(map[string]struct{})
		}
		ranks[rank][spid] = struct{}{}
		unchecked[spid] = struct{}{}
	}
	var capacities map[string]int64
	for i, rank := range slices.Sorted(maps.Keys(ranks)) {
		// Each pass reads every node, so one pass checks all ranks after the best.
		if i < 2 {
			spids := ranks[rank]
			if i == 1 {
				spids = unchecked
			}
			if capacities, err = s.collectSuperpodCapacitiesWithFit(spids, task, ctx.demandPods); err != nil {
				return err
			}
		}
		found := false
		for spid := range ranks[rank] {
			delete(unchecked, spid)
			if capacities[spid] >= ctx.demandPods && anchorFits(spid) {
				ctx.superpodCapacities[spid] = max(ctx.superpodCapacities[spid], ctx.demandPods)
				found = true
			} else {
				ctx.superpodCapacities[spid] = 0
			}
		}
		if found {
			break
		}
	}
	return nil
}

// rejectNodesBySuperpod walks the candidate nodes once and mutates *nodes and
// failedNodes in place:
//
//   - Nodes without a superpodid label are always rejected (SuperpodNodeOutside).
//   - Anchored: reject nodes outside the task's superpods (SuperpodMismatch).
//   - Unanchored: reject nodes of superpods whose capacity cannot hold the
//     task's total request (SuperpodInsufficientCapacity).
//
// The derived filtering state (podRequest, totalPods, superpodCapacities)
// is carried by ctx, populated by applySuperpodFilter, so it does not need to
// be passed as loose parameters.
//
// Returns the number of nodes rejected.
func (s *Scheduler) rejectNodesBySuperpod(ctx *superpodContext, task *corev1.Pod, nodes *map[string]*NodeUsage, failedNodes map[string]string) int {
	rejected := 0
	bestFitCapacity := int64(0)
	if !ctx.TaskAnchored && ctx.totalPods > 0 &&
		!schedulerpolicy.NodePolicyUsesSpread(resolveNodeSchedulerPolicy(task)) {
		for _, capacity := range ctx.superpodCapacities {
			if capacity >= ctx.totalPods && (bestFitCapacity == 0 || capacity < bestFitCapacity) {
				bestFitCapacity = capacity
			}
		}
	}

	for nodeID, usage := range *nodes {
		node := s.currentNode(nodeID, usage.Node)
		spid, ok := node.Labels[util.SuperPodIDLabel]
		if !ok || spid == "" {
			failedNodes[nodeID] = common.GenReason(map[string]int{common.SuperpodNodeOutside: 1}, 1)
			klog.V(5).InfoS(common.SuperpodNodeOutside,
				"pod", klog.KObj(task), "node", nodeID,
				"taskid", ctx.TaskID,
				"reason", "node has no superpod label")
			delete(*nodes, nodeID)
			rejected++
			continue
		}
		if ctx.TaskAnchored {
			if _, inTask := ctx.Superpods[spid]; !inTask {
				failedNodes[nodeID] = common.GenReason(map[string]int{common.SuperpodMismatch: 1}, 1)
				klog.V(5).InfoS(common.SuperpodMismatch,
					"pod", klog.KObj(task), "node", nodeID,
					"taskid", ctx.TaskID,
					"nodeSuperpod", spid)
				delete(*nodes, nodeID)
				rejected++
				continue
			}
			// No recorded admission total: this task is anchored by placed pods that
			// never passed superpod admission. Validate remaining demand in the
			// anchored superpod before accepting a joining superpod-policy pod.
			if ctx.AdmittedTotal == 0 && ctx.demandPods > 0 {
				capacity := ctx.superpodCapacities[spid]
				if capacity < ctx.demandPods {
					failedNodes[nodeID] = common.GenReason(map[string]int{common.SuperpodInsufficientCapacity: 1}, 1)
					klog.V(5).InfoS(common.SuperpodInsufficientCapacity,
						"pod", klog.KObj(task), "node", nodeID,
						"taskid", ctx.TaskID,
						"superpod", spid,
						"capacity", capacity,
						"demandPods", ctx.demandPods,
						"podRequest", ctx.podRequest,
						"totalPods", ctx.totalPods)
					delete(*nodes, nodeID)
					rejected++
				}
			}
		} else {
			if ctx.totalPods > 0 {
				capacity := ctx.superpodCapacities[spid]
				reason := ""
				switch {
				case capacity < ctx.totalPods:
					reason = common.SuperpodInsufficientCapacity
				case bestFitCapacity > 0 && capacity > bestFitCapacity:
					reason = common.SuperpodNotBestFit
				}
				if reason != "" {
					failedNodes[nodeID] = common.GenReason(map[string]int{reason: 1}, 1)
					klog.V(5).InfoS(reason,
						"pod", klog.KObj(task), "node", nodeID,
						"taskid", ctx.TaskID,
						"superpod", spid,
						"capacity", capacity,
						"bestFitCapacity", bestFitCapacity,
						"podRequest", ctx.podRequest,
						"totalPods", ctx.totalPods)
					delete(*nodes, nodeID)
					rejected++
				}
			}
		}
	}
	return rejected
}

// collectRackFittingPods counts, per superpod and rack, how many copies of the
// current pod fit using the same device Fit path as scheduling.
func (s *Scheduler) collectRackFittingPods(ctx *superpodContext, task *corev1.Pod, nodes *map[string]*NodeUsage) error {
	resourceRequests, err := device.Resourcereqs(task)
	if err != nil {
		return fmt.Errorf("failed to calculate per-pod device requests: %w", err)
	}
	hostFitLimits, err := s.hostResourceFitLimits(task, *nodes)
	if err != nil {
		return err
	}
	for nodeID, usage := range *nodes {
		if usage == nil || usage.Node == nil {
			continue
		}
		node := s.currentNode(nodeID, usage.Node)
		spid, ok := node.Labels[util.SuperPodIDLabel]
		if !ok || spid == "" {
			continue
		}
		rack, ok := node.Labels[util.RackIDLabel]
		if !ok || rack == "" {
			continue
		}
		fittingPods := s.countFittingPods(usage, task, resourceRequests, hostFitLimits[nodeID])
		if fittingPods == 0 {
			continue
		}
		if ctx.RackFittingPods[spid] == nil {
			ctx.RackFittingPods[spid] = make(map[string]int64)
		}
		ctx.RackFittingPods[spid][rack] += fittingPods
	}
	klog.V(5).InfoS("Superpod rack fitting pod counts",
		"taskid", ctx.TaskID,
		"rackNodeCounts", ctx.RackFittingPods)
	return nil
}

type devicePodDemand struct {
	slots            int64
	minDevices       int64
	memory           int64
	memoryPercentage int64
	cores            int64
}

// countFittingPods returns how many copies of pod fit the node, within its
// remaining host resources. Plain NVIDIA (hami-core and cgroup time-slicing)
// and RemoteGPU capacity is estimated from device slots and per-device
// memory/core headroom; the others, including NVIDIA MIG and MPS v3, replay
// Fit. Multi-GPU cgroup pods are counted only among cards that would receive
// the same hard memory limit, matching NVIDIA Fit. A device counts when the
// pod or a sibling that requests its type accepts it.
func (s *Scheduler) countFittingPods(
	node *NodeUsage,
	pod *corev1.Pod,
	resourceRequests device.PodDeviceRequests,
	hostFitLimit int64,
	siblings ...superpodSibling,
) int64 {
	if node == nil || node.Node == nil || pod == nil {
		return 0
	}
	demands := podDeviceDemands(pod, resourceRequests)
	if len(demands) == 0 {
		return 0
	}
	mutex := util.PolicyContains(util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod), util.GPUSchedulerPolicyMutex)
	fittingPods := int64(math.MaxInt64)
	for deviceType, demand := range demands {
		if demand.slots <= 0 {
			continue
		}
		// Every backend has its own card, core and memory rules, so Fit counts
		// the pods. Plain NVIDIA (hami-core and cgroup time-slicing) keeps the
		// arithmetic below, which knows no NUMA nodes, MIG layouts, or MPS v3 rules.
		_, registered := device.GetDevices()[deviceType]
		numaBind, _ := strconv.ParseBool(pod.Annotations[nvidia.NumaBind])
		byFit := mutex || numaBind || registered && (deviceType != nvidia.NvidiaGPUDevice || nvidiaNeedsFit(node, pod, siblings))
		// A RemoteGPU Fit that runs out of cards reads the fleet over the network.
		if byFit && !remoteDeviceType(deviceType) {
			fittingPods = min(fittingPods, countPodsByFit(node, pod, resourceRequests, deviceType, hostFitLimit, siblings...))
			continue
		}
		var cordoned map[string]struct{}
		if backend, ok := device.GetDevices()[deviceType].(device.CordonAware); ok {
			cordoned = backend.CordonedDevices(node.Node.Annotations)
		}
		selector, _ := device.GetDevices()[deviceType].(device.PodDeviceSelector)
		// A card taken whole serves one pod, as under the mutex policy, and all
		// containers of that pod.
		someWhole, allWhole := wholeRemoteCards(resourceRequests, deviceType)
		exclusive := mutex || allWhole
		type capacityPool struct {
			deviceCapacities []int64
			availableSlots   int64
			largestCard      int64
		}
		pools := map[string]*capacityPool{}
		poolFor := func(key string) *capacityPool {
			pool := pools[key]
			if pool == nil {
				pool = &capacityPool{deviceCapacities: make([]int64, 0, len(node.Devices.DeviceLists))}
				pools[key] = pool
			}
			return pool
		}
		for _, ds := range node.Devices.DeviceLists {
			if ds == nil || ds.Device == nil || !ds.Device.Health ||
				ds.Device.DeviceVendor != deviceType ||
				!deviceTypeMatches(ds.Device.Type, deviceType) {
				continue
			}
			usage := ds.Device
			if _, blocked := cordoned[usage.ID]; blocked {
				continue
			}
			if selector != nil && !selector.PodAcceptsDevice(pod, usage) &&
				!slices.ContainsFunc(siblings, func(p superpodSibling) bool {
					return p.types[deviceType] && selector.PodAcceptsDevice(p.pod, usage)
				}) {
				continue
			}
			slots := max(usage.Count-usage.Used, 0)
			if exclusive {
				// An idle card takes one pod, a used one none.
				slots = min(slots, max(1-usage.Used, 0))
			}
			if slots == 0 {
				continue
			}
			deviceCapacity := slots
			memoryPerSlot := ceilDiv(demand.memory, demand.slots)
			if demand.memoryPercentage > 0 && usage.Totalmem <= 0 {
				deviceCapacity = 0
			}
			if demand.memoryPercentage > 0 {
				percentPerSlot := ceilDiv(demand.memoryPercentage, demand.slots)
				// Fit truncates fractional MB. Keep the 1 MB minimum for backends such as AMD.
				memoryPerSlot = saturatingAdd(memoryPerSlot,
					max(saturatingMultiply(usage.Totalmem, percentPerSlot)/100, 1))
			}
			if memoryPerSlot > 0 {
				deviceCapacity = min(deviceCapacity,
					max(usage.Totalmem-usage.Usedmem, 0)/memoryPerSlot)
			}
			coresPerSlot := ceilDiv(demand.cores, demand.slots)
			// cgroup time-slicing has no core quota, matching NVIDIA Fit.
			if usage.Mode == nvidia.CgroupMode {
				coresPerSlot = 0
			}
			// As in NVIDIA Fit: a request for all 100 cores needs a GPU no pod
			// uses, and a request without cores needs a GPU with cores left.
			if deviceType == nvidia.NvidiaGPUDevice {
				if usage.Totalcore == 100 && coresPerSlot == 100 && usage.Used > 0 {
					deviceCapacity = 0
				}
				if usage.Totalcore != 0 && coresPerSlot == 0 && usage.Usedcores >= usage.Totalcore {
					deviceCapacity = 0
				}
			}
			if coresPerSlot > 0 {
				deviceCapacity = min(deviceCapacity,
					max(usage.Totalcore-usage.Usedcores, 0)/coresPerSlot)
			}
			if deviceCapacity > 0 {
				// A multi-GPU cgroup container has one hard memory limit, so
				// cards that would receive different limits cannot share a pod.
				key := ""
				if demand.minDevices > 1 && usage.Mode == nvidia.CgroupMode {
					key = "cgroup:" + strconv.FormatInt(memoryPerSlot, 10)
				}
				if remoteDeviceType(deviceType) {
					// A pod gets all its remote cards from one server.
					key = remotegpu.ServerOf(usage.ID)
				}
				pool := poolFor(key)
				pool.deviceCapacities = append(pool.deviceCapacities, deviceCapacity)
				pool.availableSlots = saturatingAdd(pool.availableSlots, deviceCapacity)
				pool.largestCard = max(pool.largestCard, usage.Totalmem)
			}
		}
		var typeFit int64
		for _, pool := range pools {
			slotsPerPod := demand.slots
			if exclusive {
				// The containers of a RemoteGPU pod share the cards it holds,
				// as far as their memory allows when no card is taken whole.
				slotsPerPod = demand.minDevices
				if !someWhole {
					slotsPerPod = max(slotsPerPod, ceilDiv(demand.memory, max(pool.largestCard, 1)))
				}
			}
			typeFit = saturatingAdd(typeFit, countPodsWithDistinctDevices(
				pool.deviceCapacities, pool.availableSlots, slotsPerPod, demand.minDevices))
		}
		fittingPods = min(fittingPods, typeFit)
	}
	return min(fittingPods, max(hostFitLimit, 0))
}

// nvidiaNeedsFit reports whether NVIDIA capacity on node must be counted with
// Fit instead of linear memory/core division. MIG placement depends on slice
// profiles and free placements, and MPS v3 depends on SM geometry, compute
// strategy, remainder chunks, and running pods.
func nvidiaNeedsFit(node *NodeUsage, pod *corev1.Pod, siblings []superpodSibling) bool {
	for _, ds := range node.Devices.DeviceLists {
		if ds == nil || ds.Device == nil || !ds.Device.Health ||
			ds.Device.DeviceVendor != nvidia.NvidiaGPUDevice ||
			!deviceTypeMatches(ds.Device.Type, nvidia.NvidiaGPUDevice) {
			continue
		}
		if ds.Device.Mode == nvidia.MigMode || nvidia.UsesMPSV3Compute(ds.Device) {
			return true
		}
	}
	hasMPSV3Annotation := func(p *corev1.Pod) bool {
		for _, key := range nvidia.MPSV3RequestAnnotations {
			if _, ok := p.Annotations[key]; ok {
				return true
			}
		}
		return false
	}
	if hasMPSV3Annotation(pod) {
		return true
	}
	return slices.ContainsFunc(siblings, func(s superpodSibling) bool {
		return s.types[nvidia.NvidiaGPUDevice] && hasMPSV3Annotation(s.pod)
	})
}

// wholeRemoteCards reports whether some and whether all containers get their
// remote cards whole: they name no memory, or HAMi-core is not there to enforce it.
func wholeRemoteCards(requests device.PodDeviceRequests, deviceType string) (some, all bool) {
	if !remoteDeviceType(deviceType) {
		return false, false
	}
	all = true
	for _, ctr := range requests {
		if request := ctr[deviceType]; request.Nums > 0 {
			whole := request.Memreq == 0 || remotegpu.RemoteGPULibImage == ""
			some, all = some || whole, all && whole
		}
	}
	return some, all
}

// countPodsByFit replays backend placement on private device copies. Core
// masks cannot be divided per card: placement can span cards and depends on
// the identities and topology of the free cores. Under the mutex policy free
// slots do not count either, since a pod only gets idle cards. When no more
// copies of the pod fit, copies of the siblings follow.
// Only then does a pod that does not fit need a rollback.
func countPodsByFit(node *NodeUsage, pod *corev1.Pod, requests device.PodDeviceRequests, deviceType string, hostFitLimit int64, siblings ...superpodSibling) int64 {
	return countPodsByFitChoices(node, pod, requests, deviceType, hostFitLimit, 0, siblings...)
}

// A positive ownCount bounds each known choice when validating a mixed task.
func countPodsByFitChoices(node *NodeUsage, pod *corev1.Pod, requests device.PodDeviceRequests, deviceType string, hostFitLimit, ownCount int64, siblings ...superpodSibling) int64 {
	copyNode := &NodeUsage{
		Node:     node.Node,
		NodeInfo: node.NodeInfo,
		Devices: schedulerpolicy.DeviceUsageList{
			Policy:   node.Devices.Policy,
			NumaBind: node.Devices.NumaBind,
		},
	}
	var limit int64
	for _, entry := range node.Devices.DeviceLists {
		if entry == nil || entry.Device == nil || entry.Device.DeviceVendor != deviceType || !deviceTypeMatches(entry.Device.Type, deviceType) {
			continue
		}
		dev := entry.Device.DeepCopy()
		if dev.Health {
			limit = saturatingAdd(limit, max(dev.Count-dev.Used, 0))
		}
		copyNode.Devices.DeviceLists = append(copyNode.Devices.DeviceLists, &schedulerpolicy.DeviceListsScore{Device: dev})
	}
	limit = min(limit, max(hostFitLimit, 0))
	if limit == 0 {
		return 0
	}
	nodeInfo := node.NodeInfo
	if nodeInfo == nil {
		nodeInfo = &device.NodeInfo{ID: node.Node.Name, Node: node.Node}
	}
	types := map[string]struct{}{deviceType: {}}
	choices := []superpodSibling{{pod: pod, requests: requests, count: ownCount}}
	for _, sibling := range siblings {
		if sibling.types[deviceType] && sibling.pod != pod {
			choices = append(choices, sibling)
		}
	}
	place := func(pod *corev1.Pod, requests device.PodDeviceRequests) bool {
		weights, err := util.GetDeviceScoringWeightsByPod(pod)
		if err != nil {
			return false
		}
		initCount := len(pod.Spec.InitContainers)
		peak := snapshotPeakUsage(copyNode.Devices)
		allocs, fit, _ := allocateInitContainers(copyNode, node.Node.Name, requests, pod, nodeInfo, types, sidecarInitIndexes(pod), initCount, peak, weights)
		if !fit {
			return false
		}
		score := schedulerpolicy.NodeScore{Devices: allocs}
		if _, fit = allocateAppContainers(&score, copyNode, requests, pod, nodeInfo, types, initCount, node.Node.Name, weights); !fit {
			return false
		}
		applyPeakUsage(copyNode, copyNode, peak)
		// Fit reads the pods on a card, e.g. their MetaX app class. Without a
		// UID the copy is another pod to the next one.
		replica := *pod
		replica.UID = ""
		placed := &device.PodInfo{Pod: &replica, NodeID: node.Node.Name, Devices: device.CollapseInitContainerUsage(pod, score.Devices), RawDevices: score.Devices}
		for _, ctrDevices := range placed.Devices[deviceType] {
			for _, d := range ctrDevices {
				for _, entry := range copyNode.Devices.DeviceLists {
					if entry.Device.ID == d.UUID && !slices.Contains(entry.Device.PodInfos, placed) {
						entry.Device.PodInfos = append(entry.Device.PodInfos, placed)
					}
				}
			}
		}
		return true
	}
	var count int64
	for i, choice := range choices {
		filtered := make(device.PodDeviceRequests, len(choice.requests))
		for c, req := range choice.requests {
			if r, ok := req[deviceType]; ok && r.Nums > 0 {
				filtered[c] = device.ContainerDeviceRequests{deviceType: r}
			}
		}
		var placed int64
		for count < limit && (ownCount == 0 || placed < choice.count) {
			var before []*schedulerpolicy.DeviceListsScore
			if i < len(choices)-1 {
				for _, entry := range copyNode.Devices.DeviceLists {
					before = append(before, &schedulerpolicy.DeviceListsScore{Device: entry.Device.DeepCopy()})
				}
			}
			if !place(choice.pod, filtered) {
				copyNode.Devices.DeviceLists = before
				break
			}
			count++
			placed++
		}
	}
	return count
}

func countPodsWithDistinctDevices(deviceCapacities []int64, totalSlots, slotsPerPod, minDevicesPerPod int64) int64 {
	if slotsPerPod <= 0 || minDevicesPerPod <= 0 || totalSlots <= 0 {
		return 0
	}
	low, high := int64(0), totalSlots/slotsPerPod
	for low < high {
		distance := high - low
		mid := low + distance/2 + distance%2
		var distinctAllocations int64
		for _, capacity := range deviceCapacities {
			distinctAllocations = saturatingAdd(distinctAllocations, min(capacity, mid))
		}
		if distinctAllocations >= saturatingMultiply(mid, minDevicesPerPod) {
			low = mid
		} else {
			high = mid - 1
		}
	}
	return low
}

func podDeviceDemands(pod *corev1.Pod, requests device.PodDeviceRequests) map[string]devicePodDemand {
	merge := func(dst map[string]devicePodDemand, src map[string]devicePodDemand) {
		for deviceType, demand := range src {
			current := dst[deviceType]
			current.slots = saturatingAdd(current.slots, demand.slots)
			current.minDevices = max(current.minDevices, demand.minDevices)
			current.memory = saturatingAdd(current.memory, demand.memory)
			current.memoryPercentage = saturatingAdd(current.memoryPercentage, demand.memoryPercentage)
			current.cores = saturatingAdd(current.cores, demand.cores)
			dst[deviceType] = current
		}
	}
	maximize := func(dst map[string]devicePodDemand, src map[string]devicePodDemand) {
		for deviceType, demand := range src {
			current := dst[deviceType]
			current.slots = max(current.slots, demand.slots)
			current.minDevices = max(current.minDevices, demand.minDevices)
			current.memory = max(current.memory, demand.memory)
			current.memoryPercentage = max(current.memoryPercentage, demand.memoryPercentage)
			current.cores = max(current.cores, demand.cores)
			dst[deviceType] = current
		}
	}
	requestDemand := func(requests device.ContainerDeviceRequests) map[string]devicePodDemand {
		demands := make(map[string]devicePodDemand)
		for deviceType, request := range requests {
			if request.Nums <= 0 {
				continue
			}
			demand := devicePodDemand{slots: request.Nums, minDevices: request.Nums}
			if request.Memreq > 0 {
				demand.memory = saturatingMultiply(request.Nums, request.Memreq)
			} else if request.MemPercentagereq > 0 && request.MemPercentagereq != 101 {
				demand.memoryPercentage = saturatingMultiply(request.Nums, request.MemPercentagereq)
			}
			if request.TotalCoresreq > 0 {
				demand.cores = request.TotalCoresreq
			} else {
				demand.cores = saturatingMultiply(request.Nums, request.Coresreq)
			}
			demands[deviceType] = demand
		}
		return demands
	}

	appDemand := make(map[string]devicePodDemand)
	initDemand := make(map[string]devicePodDemand)
	persistentSidecars := make(map[string]devicePodDemand)
	sidecarIndexes := sidecarInitIndexes(pod)
	for i, containerRequests := range requests {
		containerDemand := requestDemand(containerRequests)
		if i >= len(pod.Spec.InitContainers) {
			merge(appDemand, containerDemand)
			continue
		}
		stageDemand := make(map[string]devicePodDemand, len(persistentSidecars)+len(containerDemand))
		merge(stageDemand, persistentSidecars)
		merge(stageDemand, containerDemand)
		maximize(initDemand, stageDemand)
		if _, sidecar := sidecarIndexes[i]; sidecar {
			merge(persistentSidecars, containerDemand)
		}
	}
	merge(appDemand, persistentSidecars)
	maximize(appDemand, initDemand)
	for deviceType, demand := range appDemand {
		if demand.slots <= 0 {
			delete(appDemand, deviceType)
		}
	}
	return appDemand
}

func ceilDiv(value, divisor int64) int64 {
	if value <= 0 || divisor <= 0 {
		return 0
	}
	return 1 + (value-1)/divisor
}

func saturatingAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func saturatingMultiply(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

// existingPodRequests accounts for resources still allocated during an in-place resize.
func existingPodRequests(pod *corev1.Pod) corev1.ResourceList {
	return resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{
		UseStatusResources: true,
		InPlacePodLevelResourcesVerticalScalingEnabled: true,
	})
}

// hostResourceFitLimits returns how many copies of pod the CPU, memory, storage,
// hugepages, extended resources and pod slots of each node have room for, next
// to the assigned pods and to the expected ones.
func (s *Scheduler) hostResourceFitLimits(pod *corev1.Pod, nodes map[string]*NodeUsage, expected ...*device.PodInfo) (map[string]int64, error) {
	if pod == nil {
		return map[string]int64{}, nil
	}
	limits, err := s.hostResourceFitLimitsOf([]*corev1.Pod{pod}, nodes, expected...)
	if err != nil {
		return nil, err
	}
	return limits[0], nil
}

// hostResourceFitLimitsOf returns the hostResourceFitLimits of each of pods.
// None of them counts as assigned. It reads the assigned pods once.
func (s *Scheduler) hostResourceFitLimitsOf(pods []*corev1.Pod, nodes map[string]*NodeUsage, expected ...*device.PodInfo) ([]map[string]int64, error) {
	// Hugepages and extended resources limit a node the same way. HAMi's own
	// resources are left to the device fit. An extended resource that no node
	// lists is not provided by a device plugin, so nothing is known about it.
	deviceNames := deviceResourceNames()
	allocatables := make(map[string]corev1.ResourceList, len(nodes))
	advertised := make(map[corev1.ResourceName]bool)
	for nodeID, usage := range nodes {
		if usage != nil && usage.Node != nil {
			allocatables[nodeID] = s.currentNode(nodeID, usage.Node).Status.Allocatable
			for name := range allocatables[nodeID] {
				advertised[name] = true
			}
		}
	}
	type podRequest struct {
		storage, cpu, memory int64
		other                corev1.ResourceList
	}
	podRequests := make([]podRequest, len(pods))
	uids, names := make(map[types.UID]bool, len(pods)), make(map[string]bool, len(pods))
	var anyStorage, anyOther bool
	for i, pod := range pods {
		names[pod.Namespace+"/"+pod.Name] = true
		if pod.UID != "" {
			uids[pod.UID] = true
		}
		requests := resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{})
		request := podRequest{storage: requests.StorageEphemeral().Value(), other: requests}
		if quantity, ok := requests[corev1.ResourceCPU]; ok {
			request.cpu = quantity.MilliValue()
		}
		if quantity, ok := requests[corev1.ResourceMemory]; ok {
			request.memory = quantity.Value()
		}
		maps.DeleteFunc(requests, func(name corev1.ResourceName, quantity resource.Quantity) bool {
			hugepages := strings.HasPrefix(string(name), corev1.ResourceHugePagesPrefix)
			extended := strings.Contains(string(name), "/") && advertised[name] && !deviceNames[string(name)]
			return quantity.Value() <= 0 || !hugepages && !extended
		})
		anyStorage, anyOther = anyStorage || request.storage > 0, anyOther || len(requests) > 0
		podRequests[i] = request
	}

	type podAssignment struct {
		pod      *corev1.Pod
		nodeName string
	}
	podsByKey := make(map[string]podAssignment)
	addPod := func(existing *corev1.Pod, nodeName string) {
		// A bound terminating pod keeps its host resources during graceful
		// shutdown; an unbound terminating reservation never occupied a node.
		if existing == nil || nodeName == "" ||
			uids[existing.UID] || names[existing.Namespace+"/"+existing.Name] ||
			(util.IsPodTerminating(existing) && existing.Spec.NodeName == "") || util.IsPodInTerminatedState(existing) {
			return
		}
		key := existing.Namespace + "/" + existing.Name
		assignment, found := podsByKey[key]
		if !found || assignment.nodeName == "" {
			podsByKey[key] = podAssignment{pod: existing, nodeName: nodeName}
		}
	}
	if s.podLister != nil {
		pods, err := s.podLister.List(labels.Everything())
		if err != nil {
			return nil, fmt.Errorf("failed to list pods for node resource capacity: %w", err)
		}
		for _, existing := range pods {
			addPod(existing, existing.Spec.NodeName)
		}
	}
	if s.podManager != nil {
		for _, podInfo := range s.podManager.ListPodsInfo() {
			if podInfo != nil {
				addPod(podInfo.Pod, podInfo.NodeID)
			}
		}
	}
	for _, podInfo := range expected {
		addPod(podInfo.Pod, podInfo.NodeID)
	}

	usedCPUByNode := make(map[string]int64)
	usedPodsByNode := make(map[string]int64)
	usedMemoryByNode := make(map[string]int64)
	usedStorageByNode := make(map[string]int64)
	usedOtherByNode := make(map[string]corev1.ResourceList)
	for _, assignment := range podsByKey {
		usedPodsByNode[assignment.nodeName]++
		used := existingPodRequests(assignment.pod)
		if anyStorage {
			usedStorageByNode[assignment.nodeName] = saturatingAdd(
				usedStorageByNode[assignment.nodeName], used.StorageEphemeral().Value())
		}
		if quantity, ok := used[corev1.ResourceCPU]; ok {
			usedCPUByNode[assignment.nodeName] = saturatingAdd(
				usedCPUByNode[assignment.nodeName], quantity.MilliValue())
		}
		if quantity, ok := used[corev1.ResourceMemory]; ok {
			usedMemoryByNode[assignment.nodeName] = saturatingAdd(
				usedMemoryByNode[assignment.nodeName], quantity.Value())
		}
		if anyOther {
			usedOtherByNode[assignment.nodeName] = topologyGangAddRequests(usedOtherByNode[assignment.nodeName], used)
		}
	}

	limits := make([]map[string]int64, len(pods))
	for i, request := range podRequests {
		limits[i] = make(map[string]int64, len(nodes))
		for nodeID, usage := range nodes {
			limit := int64(math.MaxInt64)
			if usage == nil || usage.Node == nil {
				limits[i][nodeID] = 0
				continue
			}
			allocatable := allocatables[nodeID]
			if quantity, ok := allocatable[corev1.ResourcePods]; ok {
				limit = max(quantity.Value()-usedPodsByNode[nodeID], 0)
			}
			if request.storage > 0 {
				remaining := max(allocatable.StorageEphemeral().Value()-usedStorageByNode[nodeID], 0)
				limit = min(limit, remaining/request.storage)
			}
			if request.cpu > 0 {
				if quantity, ok := allocatable[corev1.ResourceCPU]; ok {
					limit = min(limit, max(quantity.MilliValue()-usedCPUByNode[nodeID], 0)/request.cpu)
				}
			}
			if request.memory > 0 {
				if quantity, ok := allocatable[corev1.ResourceMemory]; ok {
					limit = min(limit, max(quantity.Value()-usedMemoryByNode[nodeID], 0)/request.memory)
				}
			}
			for name, quantity := range request.other {
				have, used := allocatable[name], usedOtherByNode[nodeID][name]
				limit = min(limit, max(have.Value()-used.Value(), 0)/quantity.Value())
			}
			limits[i][nodeID] = limit
		}
	}
	return limits, nil
}

// deviceResourceNames returns the resource names of the HAMi backends.
func deviceResourceNames() map[string]bool {
	names := make(map[string]bool)
	for _, dev := range device.GetDevices() {
		if dev != nil {
			res := dev.GetResourceNames()
			names[res.ResourceCountName], names[res.ResourceMemoryName], names[res.ResourceCoreName] = true, true, true
			for _, name := range res.ExtraResourceNames {
				names[name] = true
			}
		}
	}
	return names
}

// singleSuperpodPodRequest counts the device shares one pod requests across
// all HAMi backends. Restartable init containers overlap later init
// containers and the app, so include them in each subsequent stage.
func singleSuperpodPodRequest(pod *corev1.Pod) (int64, error) {
	if pod == nil {
		return 0, nil
	}
	counts, err := device.Resourcereqs(pod)
	if err != nil {
		return 0, err
	}
	initCnt := len(pod.Spec.InitContainers)
	var persistent, appTotal, initMax int64
	for i, reqMap := range counts {
		var containerReq int64
		for _, r := range reqMap {
			if r.Nums > 0 {
				containerReq = saturatingAdd(containerReq, r.Nums)
			}
		}
		if i < initCnt {
			initMax = max(initMax, saturatingAdd(persistent, containerReq))
			if util.IsSidecarContainer(&pod.Spec.InitContainers[i]) {
				persistent = saturatingAdd(persistent, containerReq)
			}
		} else {
			appTotal = saturatingAdd(appTotal, containerReq)
		}
	}
	return max(initMax, saturatingAdd(persistent, appTotal)), nil
}

// resolveTaskIDSuperpodTotal lists every ReplicaSet labeled with the given
// taskid and returns the aggregate replica count of matching workloads that
// request HAMi devices. A template whose request cannot be read still asks for
// devices, so its replicas count.
func resolveTaskIDSuperpodTotal(replicaSetLister appslisters.ReplicaSetLister, namespace, taskID string) (int64, error) {
	if replicaSetLister == nil || strings.TrimSpace(taskID) == "" {
		return 0, nil
	}
	replicaSets, err := replicaSetLister.ReplicaSets(namespace).List(labels.Set{util.TaskIDLabel: taskID}.AsSelector())
	if err != nil {
		return 0, err
	}
	var total int64
	for _, rs := range replicaSets {
		if rs.Spec.Replicas == nil || *rs.Spec.Replicas <= 0 {
			continue
		}
		// Evaluate the device request from the ReplicaSet's pod template so
		// we don't depend on a living instance.
		templatePod := &corev1.Pod{Spec: rs.Spec.Template.Spec}
		podReq, err := singleSuperpodPodRequest(templatePod)
		if err != nil {
			klog.ErrorS(err, "Cannot read the device request of a ReplicaSet template", "replicaSet", klog.KObj(rs))
		} else if podReq <= 0 {
			continue
		}
		total += int64(*rs.Spec.Replicas)
	}
	return total, nil
}

// superpodOwnerReplicas returns the desired replica count declared by the pod's
// owning controller and true when such an owner is resolvable. A missing,
// zero-count, or device-less owner yields (0, false).
func (s *Scheduler) superpodOwnerReplicas(task *corev1.Pod) (int64, bool, error) {
	if len(task.OwnerReferences) == 0 {
		return 0, false, nil
	}
	request, err := singleSuperpodPodRequest(task)
	if err != nil {
		return 0, false, err
	}
	if request <= 0 {
		return 0, false, nil
	}
	return s.ownerReplicas(task)
}

// ownerReplicas reads the replica count without looking at the pod's request.
func (s *Scheduler) ownerReplicas(task *corev1.Pod) (int64, bool, error) {
	owner := task.OwnerReferences[0]
	klog.V(4).InfoS("Superpod total request: resolving from owner reference",
		"ownerKind", owner.Kind, "ownerName", owner.Name)
	switch owner.Kind {
	case "ReplicaSet":
		if s.replicaSetLister == nil {
			return 0, false, nil
		}
		rs, err := s.replicaSetLister.ReplicaSets(task.Namespace).Get(owner.Name)
		if err != nil && !apierrors.IsNotFound(err) {
			klog.V(4).ErrorS(err, "Superpod total request: failed to get owner",
				"ownerKind", owner.Kind, "ownerName", owner.Name)
			return 0, false, fmt.Errorf("failed to get owner %s %s: %w", owner.Kind, owner.Name, err)
		}
		if err == nil && rs != nil && rs.Spec.Replicas != nil && *rs.Spec.Replicas > 0 {
			return int64(*rs.Spec.Replicas), true, nil
		}
	case "StatefulSet":
		if s.statefulSetLister == nil {
			return 0, false, nil
		}
		sts, err := s.statefulSetLister.StatefulSets(task.Namespace).Get(owner.Name)
		if err != nil && !apierrors.IsNotFound(err) {
			klog.V(4).ErrorS(err, "Superpod total request: failed to get owner",
				"ownerKind", owner.Kind, "ownerName", owner.Name)
			return 0, false, fmt.Errorf("failed to get owner %s %s: %w", owner.Kind, owner.Name, err)
		}
		if err == nil && sts != nil && sts.Spec.Replicas != nil && *sts.Spec.Replicas > 0 {
			return int64(*sts.Spec.Replicas), true, nil
		}
	case "Job":
		if s.jobLister == nil {
			return 0, false, nil
		}
		job, err := s.jobLister.Jobs(task.Namespace).Get(owner.Name)
		if err != nil && !apierrors.IsNotFound(err) {
			klog.V(4).ErrorS(err, "Superpod total request: failed to get owner",
				"ownerKind", owner.Kind, "ownerName", owner.Name)
			return 0, false, fmt.Errorf("failed to get owner %s %s: %w", owner.Kind, owner.Name, err)
		}
		if err == nil && job != nil {
			if active := jobActivePods(job); active > 0 {
				return active, true, nil
			}
		}
	}
	return 0, false, nil
}

// jobActivePods returns how many pods a Job runs at once. Like the Job
// controller, it caps parallelism at the completions still outstanding, so a
// Job whose earlier pods succeeded is not sized for pods it will not start.
func jobActivePods(job *batchv1.Job) int64 {
	if job.Spec.Parallelism == nil || *job.Spec.Parallelism <= 0 {
		return 0
	}
	active := int64(*job.Spec.Parallelism)
	if job.Spec.Completions != nil {
		active = min(active, int64(*job.Spec.Completions)-int64(job.Status.Succeeded))
	}
	return max(active, 0)
}

func hasDevices(devices device.PodDevices) bool {
	for _, containers := range devices {
		for _, allocated := range containers {
			if len(allocated) > 0 {
				return true
			}
		}
	}
	return false
}

func superpodAdmittedTotal(pod *corev1.Pod) (int64, bool) {
	if pod == nil || pod.Annotations == nil {
		return 0, false
	}
	raw, ok := pod.Annotations[util.SuperpodAdmittedTotalAnnotation]
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// resolveSuperpodTotalRequest derives the number of pods the whole task
// requests, in priority order:
//  1. Explicit hami.io/superpod-total-request label, expressed in device shares.
//  2. Aggregation across same-taskid ReplicaSets.
//  3. Pod's own owner controller replicas.
//  4. Fallback to one pod.
//
// single is the task's single-pod device-share request, used to convert the
// legacy explicit label value into a pod count.
func (s *Scheduler) resolveSuperpodTotalRequest(task *corev1.Pod, single int64) (int64, error) {
	if task == nil || single <= 0 {
		return 0, nil
	}
	// Priority 1: explicit label.
	if raw, ok := task.Labels[util.SuperpodTotalRequestLabel]; ok {
		declared, parseErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if parseErr != nil || declared <= 0 {
			klog.V(4).InfoS("Superpod total request: invalid or non-positive label, ignoring",
				"labelValue", raw, "err", parseErr)
		} else {
			pods := declared / single
			if declared%single != 0 {
				pods++
			}
			klog.V(4).InfoS("Superpod total request resolved from explicit label",
				"declaredDeviceShares", declared, "singlePodRequest", single, "totalPods", pods)
			return pods, nil
		}
	}
	// Priority 2: same-taskid ReplicaSets.
	if taskid := task.Labels[util.TaskIDLabel]; taskid != "" && s.replicaSetLister != nil {
		if total, resolveErr := resolveTaskIDSuperpodTotal(s.replicaSetLister, task.Namespace, taskid); resolveErr == nil && total > 0 {
			klog.V(4).InfoS("Superpod total request resolved from task's ReplicaSets",
				"taskid", taskid, "totalPods", total)
			return total, nil
		} else if resolveErr != nil {
			klog.V(4).ErrorS(resolveErr, "Superpod total request: failed to resolve task's ReplicaSets",
				"taskid", taskid)
		} else {
			klog.V(4).InfoS("Superpod total request: taskid aggregation returned zero, falling back",
				"taskid", taskid, "namespace", task.Namespace,
				"singlePodRequest", single)
		}
	}
	// Priority 3: owner controller replicas.
	if r, ok, err := s.superpodOwnerReplicas(task); err != nil {
		return 0, err
	} else if ok && r > 0 {
		klog.V(4).InfoS("Superpod total pods resolved from owner controller",
			"pod", klog.KObj(task), "totalPods", r)
		return r, nil
	}
	// Priority 4: single-pod request.
	klog.V(4).InfoS("Superpod total request fell back to one pod")
	return 1, nil
}

// collectSuperpodCapacities computes how many copies of the current pod fit in
// each requested superpod using a full node snapshot, then reserves the
// outstanding replica counts of other tasks already anchored there.
func (s *Scheduler) collectSuperpodCapacities(spids map[string]struct{}, currentTask *corev1.Pod) (map[string]int64, error) {
	return s.collectSuperpodCapacitiesWithFit(spids, currentTask, 0)
}

func (s *Scheduler) collectSuperpodCapacitiesWithFit(spids map[string]struct{}, currentTask *corev1.Pod, fitLimit int64) (map[string]int64, error) {
	capacities := make(map[string]int64, len(spids))
	if len(spids) == 0 {
		return capacities, nil
	}
	if currentTask == nil {
		return capacities, nil
	}
	resourceRequests, err := device.Resourcereqs(currentTask)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate per-pod device requests: %w", err)
	}
	// Use the actual task so device usage reflects its policy, then apply the
	// kube-scheduler hard filters before counting capacity. Devices held by a
	// GPUReservation are taken, as Filter counts them. A simulation does not hold
	// allocLock, so read the pods once.
	podsInfo := s.podManager.ListPodsInfo()
	entries, owners := s.expectReservationOwners(currentTask, resourceRequests, podsInfo)
	_, overall, _, err := s.nodesUsageFrom(nil, currentTask, append(entries, podsInfo...), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to collect node usage: %w", err)
	}
	// What is reserved for the other pods of the task is room for the task.
	siblings := make(map[string]int64)
	reservedChoices := make(map[string][]string)
	owners = slices.DeleteFunc(owners, func(owner *device.PodInfo) bool {
		sibling := sameSuperpodTask(owner.Pod, currentTask)
		if sibling {
			siblings[owner.NodeID]++
			key, _ := siblingKey(owner.Pod)
			reservedChoices[owner.NodeID] = append(reservedChoices[owner.NodeID], key)
		}
		return sibling
	})
	waiting, own, err := s.waitingSuperpodSiblings(currentTask)
	if err != nil {
		return nil, err
	}
	if fitLimit > 0 {
		// Pods of the task that do not exist yet are taken as copies of this one.
		missing := fitLimit - own.count
		for _, sibling := range waiting {
			missing -= sibling.count
		}
		own.count += max(missing, 0)
	}
	// The pods of each choice need enough cards of their own.
	choices := append([]superpodSibling{own}, waiting...)
	choiceCapacities := make(map[string][]int64, len(spids))
	demands := map[string]int{}
	var demanding []*corev1.Pod
	for _, choice := range choices {
		if _, ok := demands[choice.demand]; !ok {
			demands[choice.demand] = len(demanding)
			demanding = append(demanding, choice.pod)
		}
	}
	hostLimits, err := s.hostResourceFitLimitsOf(demanding, *overall, owners...)
	if err != nil {
		return nil, err
	}
	reservations, err := s.collectAnchoredTaskReservations(spids, *overall, currentTask)
	if err != nil {
		return nil, err
	}
	count := func(usage *NodeUsage, pod *corev1.Pod, requests device.PodDeviceRequests, limit, ownCount int64, siblings ...superpodSibling) int64 {
		if fitLimit == 0 {
			return s.countFittingPods(usage, pod, requests, limit, siblings...)
		}
		var fitting int64 = math.MaxInt64
		for typ, demand := range podDeviceDemands(pod, requests) {
			if demand.slots > 0 {
				fitting = min(fitting, countPodsByFitChoices(usage, pod, requests, typ, limit, ownCount, siblings...))
			}
		}
		if fitting == math.MaxInt64 {
			return 0
		}
		return fitting
	}
	for nodeID, usage := range *overall {
		if usage == nil || usage.Node == nil {
			continue
		}
		node := s.currentNode(nodeID, usage.Node)
		if node.Spec.Unschedulable {
			continue
		}
		spid := node.Labels[util.SuperPodIDLabel]
		if _, wanted := spids[spid]; !wanted {
			continue
		}
		if fitLimit > 0 && len(waiting) == 0 && capacities[spid] >= saturatingAdd(fitLimit, reservations[spid]) {
			continue
		}
		usable := make([]superpodSibling, 0, len(waiting))
		var ownUsable bool
		if choiceCapacities[spid] == nil {
			choiceCapacities[spid] = make([]int64, len(choices))
		}
		var most int64
		base := own
		for i, choice := range choices {
			accepted, err := nodeAcceptsPod(node, choice.pod)
			if err != nil {
				return nil, fmt.Errorf("failed to match node affinity for node %q: %w", nodeID, err)
			}
			if !accepted {
				continue
			}
			if i == 0 {
				ownUsable = true
			} else {
				usable = append(usable, choice)
			}
			// Without siblings the capacity below tells the same. A superpod
			// with enough cards for a choice does not need the exact number.
			if len(waiting) == 0 || ownUsable && choiceCapacities[spid][i] >= choice.count {
				continue
			}
			limit := hostLimits[demands[choice.demand]][nodeID]
			if fitLimit > 0 {
				limit = min(limit, saturatingAdd(fitLimit, reservations[spid]))
			}
			fitting := count(usage, choice.pod, choice.requests, limit, 0)
			for _, key := range reservedChoices[nodeID] {
				if key == choice.key {
					fitting++
				}
			}
			fitting = min(fitting, limit)
			choiceCapacities[spid][i] += fitting
			if !ownUsable && fitting > most {
				base, most = choice, fitting
			}
		}
		// Siblings with other choices share the node, also one the current pod
		// cannot use.
		if ownUsable || len(usable) > 1 && most > 0 {
			limit := hostLimits[demands[base.demand]][nodeID]
			if fitLimit > 0 {
				limit = min(limit, saturatingAdd(fitLimit, reservations[spid]))
			}
			var choiceCount int64
			if fitLimit > 0 && len(waiting) > 0 {
				choiceCount = saturatingAdd(base.count, reservations[spid])
			}
			together := count(usage, base.pod, base.requests, limit, choiceCount, usable...)
			most = max(most, min(together+siblings[nodeID], limit))
		}
		capacities[spid] += most
	}
	for spid, reserved := range reservations {
		capacities[spid] -= reserved
		if capacities[spid] < 0 {
			capacities[spid] = 0
		}
	}
	for spid, fitting := range choiceCapacities {
		if len(waiting) == 0 {
			break
		}
		for i, choice := range choices {
			if fitting[i] < choice.count {
				capacities[spid] = min(capacities[spid], fitting[i])
			}
		}
	}
	klog.V(4).InfoS("Superpod capacities computed",
		"superpods", len(capacities),
		"capacities", capacities,
		"reservations", reservations)
	return capacities, nil
}

// nodeAcceptsPod checks the pod's required node affinity and tolerations.
func nodeAcceptsPod(node *corev1.Node, pod *corev1.Pod) (bool, error) {
	matches, err := nodeaffinity.GetRequiredNodeAffinity(pod).Match(node)
	if err != nil || !matches {
		return false, err
	}
	_, untolerated := corev1helpers.FindMatchingUntoleratedTaint(
		klog.Background(),
		node.Spec.Taints,
		pod.Spec.Tolerations,
		func(taint *corev1.Taint) bool {
			return taint.Effect == corev1.TaintEffectNoSchedule ||
				taint.Effect == corev1.TaintEffectNoExecute
		},
		true,
	)
	return !untolerated, nil
}

// superpodControllerTotal returns how many pods the task's controllers run
// now. It returns zero when that is unknown: a pod has no controller, or its
// controller cannot be resolved.
func (s *Scheduler) superpodControllerTotal(key superpodTaskKey, pods map[string]*corev1.Pod) int64 {
	total, err := resolveTaskIDSuperpodTotal(s.replicaSetLister, key.namespace, key.taskID)
	if err != nil {
		return 0
	}
	var owned int64
	seen := make(map[string]struct{})
	for _, pod := range pods {
		if len(pod.OwnerReferences) == 0 {
			return 0
		}
		owner := pod.OwnerReferences[0].Kind + "/" + pod.OwnerReferences[0].Name
		if _, ok := seen[owner]; ok {
			continue
		}
		seen[owner] = struct{}{}
		// A request that cannot be read still asks for devices.
		if request, err := singleSuperpodPodRequest(pod); err == nil && request <= 0 {
			return 0
		}
		replicas, ok, err := s.ownerReplicas(pod)
		if err != nil || !ok {
			return 0
		}
		owned = saturatingAdd(owned, replicas)
	}
	return max(total, owned)
}

// superpodSibling stands for count waiting pods of a task that choose the same
// cards and request the same resources on the same nodes. types holds the
// device types they request. key is equal for such pods, demand also for those
// that only choose other cards.
type superpodSibling struct {
	pod         *corev1.Pod
	requests    device.PodDeviceRequests
	types       map[string]bool
	key, demand string
	count       int64
}

// waitingSuperpodSiblings returns the unplaced pods of the task that request
// devices, those like task apart from the others. The task's total counts them
// too, and they can pick other cards.
func (s *Scheduler) waitingSuperpodSiblings(task *corev1.Pod) (siblings []superpodSibling, own superpodSibling, err error) {
	own = superpodSibling{pod: task, count: 1}
	own.key, own.demand = siblingKey(task)
	if own.requests, err = device.Resourcereqs(task); err != nil {
		return nil, own, err
	}
	if s.podLister == nil {
		return nil, own, nil
	}
	selector := labels.SelectorFromSet(labels.Set{util.TaskIDLabel: task.Labels[util.TaskIDLabel]})
	pods, err := s.podLister.Pods(task.Namespace).List(selector)
	if err != nil {
		return nil, own, fmt.Errorf("failed to list the pods of the task: %w", err)
	}
	known := map[string]int{}
	add := func(p *corev1.Pod, count int64) {
		key, demand := siblingKey(p)
		if key == own.key {
			own.count += count
			return
		}
		if i, ok := known[key]; ok {
			siblings[i].count += count
			return
		}
		requests, types := requestedDeviceTypes(p)
		if len(types) > 0 {
			known[key] = len(siblings)
			siblings = append(siblings, superpodSibling{pod: p, requests: requests, types: types, key: key, demand: demand, count: count})
		}
	}
	created := map[types.UID]int32{}
	// The lister can miss the current pod, own counts it already.
	if owner := metav1.GetControllerOf(task); owner != nil {
		created[owner.UID]++
	}
	for _, p := range pods {
		if p.UID == task.UID || util.IsPodTerminating(p) || util.IsPodInTerminatedState(p) {
			continue
		}
		if owner := metav1.GetControllerOf(p); owner != nil {
			created[owner.UID]++
		}
		if p.Spec.NodeName != "" {
			continue
		}
		if s.podManager != nil {
			if info, ok := s.podManager.GetPod(p); ok && hasDevices(info.Devices) {
				continue
			}
		}
		add(p, 1)
	}
	if s.replicaSetLister == nil {
		return siblings, own, nil
	}
	replicaSets, err := s.replicaSetLister.ReplicaSets(task.Namespace).List(selector)
	if err != nil {
		return nil, own, fmt.Errorf("failed to list the ReplicaSets of the task: %w", err)
	}
	// The total counts replicas that have no pod yet, so take their requests
	// from the template.
	for _, rs := range replicaSets {
		if rs.Spec.Replicas != nil && *rs.Spec.Replicas > created[rs.UID] {
			if p := admittedTemplate(rs); p != nil {
				add(p, int64(*rs.Spec.Replicas-created[rs.UID]))
			}
		}
	}
	return siblings, own, nil
}

// admittedTemplate returns the template as a pod, or nil when the webhook would
// refuse it. A template can name only memory or cores, the webhook adds the
// device count to its pods.
func admittedTemplate(rs *appsv1.ReplicaSet) *corev1.Pod {
	template := rs.Spec.Template.DeepCopy()
	pod := &corev1.Pod{ObjectMeta: template.ObjectMeta, Spec: template.Spec}
	pod.Namespace = rs.Namespace
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range containers {
			for _, backend := range device.GetDevices() {
				if _, err := backend.MutateAdmission(&containers[i], pod); err != nil {
					klog.V(4).ErrorS(err, "The webhook refuses the pods of a ReplicaSet", "replicaSet", klog.KObj(rs))
					return nil
				}
			}
		}
	}
	return pod
}

// picksCards reports whether an annotation selects cards by type, UUID or mode.
// The backends name them use-, nouse- or no-use-.
func picksCards(annotation string) bool {
	name := annotation[strings.LastIndex(annotation, "/")+1:]
	return strings.HasPrefix(name, "use-") || strings.HasPrefix(name, "nouse-") || strings.HasPrefix(name, "no-use-") ||
		annotation == nvidia.AllocateMode
}

// siblingKey returns the keys of superpodSibling.
func siblingKey(pod *corev1.Pod) (key, demand string) {
	d := struct {
		Init, App    []corev1.ResourceList
		NodeSelector map[string]string    `json:",omitempty"`
		NodeAffinity *corev1.NodeAffinity `json:",omitempty"`
		Tolerations  []corev1.Toleration
		Policy       string
	}{NodeSelector: pod.Spec.NodeSelector, Policy: util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod)}
	// Kubernetes copies limits to missing requests and adds two tolerations in
	// pods, a template does not have them.
	requests := func(containers []corev1.Container) (lists []corev1.ResourceList) {
		for _, c := range containers {
			list := corev1.ResourceList{}
			maps.Copy(list, c.Resources.Limits)
			maps.Copy(list, c.Resources.Requests)
			lists = append(lists, list)
		}
		return lists
	}
	d.Init, d.App = requests(pod.Spec.InitContainers), requests(pod.Spec.Containers)
	if pod.Spec.Affinity != nil {
		d.NodeAffinity = pod.Spec.Affinity.NodeAffinity
	}
	for _, t := range pod.Spec.Tolerations {
		if t.Key != corev1.TaintNodeNotReady && t.Key != corev1.TaintNodeUnreachable {
			d.Tolerations = append(d.Tolerations, t)
		}
	}
	choice := map[string]string{}
	for k, v := range pod.Annotations {
		if picksCards(k) {
			choice[k] = v
		}
	}
	demandJSON, _ := json.Marshal(d)
	choiceJSON, _ := json.Marshal(choice)
	return string(choiceJSON) + string(demandJSON), string(demandJSON)
}

func requestedDeviceTypes(pod *corev1.Pod) (device.PodDeviceRequests, map[string]bool) {
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		return nil, nil
	}
	requested := map[string]bool{}
	for _, ctr := range requests {
		for deviceType, request := range ctr {
			if request.Nums > 0 {
				requested[deviceType] = true
			}
		}
	}
	return requests, requested
}

func sameSuperpodTask(a, b *corev1.Pod) bool {
	return a.Namespace == b.Namespace && a.Labels[util.TaskIDLabel] == b.Labels[util.TaskIDLabel]
}

type superpodTaskKey struct {
	namespace string
	taskID    string
}

// collectAnchoredTaskReservations returns the remaining pod count to reserve
// in each requested superpod. When a task is anchored to multiple superpods,
// its outstanding demand is reserved in each one so a new task cannot consume
// capacity that the anchored task may still need.
func (s *Scheduler) collectAnchoredTaskReservations(spids map[string]struct{}, overall map[string]*NodeUsage, currentTask *corev1.Pod) (map[string]int64, error) {
	reservations := make(map[string]int64, len(spids))
	if s.podLister == nil {
		return nil, fmt.Errorf("pod lister is unavailable")
	}
	podInfos := s.podManager.ListPodsInfo()
	pods, err := s.podLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("failed to list pods for anchored task reservations: %w", err)
	}

	taskPods := make(map[superpodTaskKey]map[string]*corev1.Pod)
	addTaskPod := func(pod *corev1.Pod) {
		if pod == nil || util.IsPodInTerminatedState(pod) || util.IsPodTerminating(pod) {
			return
		}
		taskID := pod.Labels[util.TaskIDLabel]
		if taskID == "" {
			return
		}
		key := superpodTaskKey{namespace: pod.Namespace, taskID: taskID}
		if taskPods[key] == nil {
			taskPods[key] = make(map[string]*corev1.Pod)
		}
		taskPods[key][pod.Namespace+"/"+pod.Name] = pod
	}
	for _, pod := range pods {
		addTaskPod(pod)
	}
	// A recently scheduled pod can already be in PodManager before the pod
	// informer reflects its assignment or labels.
	for _, podInfo := range podInfos {
		if podInfo != nil {
			addTaskPod(podInfo.Pod)
		}
	}

	anchoredSuperpods := make(map[superpodTaskKey]map[string]struct{})
	accountedPodsByTask := make(map[superpodTaskKey]map[string]*corev1.Pod)
	for key, group := range taskPods {
		if currentTask != nil &&
			key.namespace == currentTask.Namespace &&
			key.taskID == currentTask.Labels[util.TaskIDLabel] {
			continue
		}
		for _, pod := range group {
			nodeName := ""
			podInfo, cached := s.podManager.GetPod(pod)
			if cached {
				nodeName = podInfo.NodeID
			}
			if nodeName == "" && pod.Annotations != nil && !s.reservationReleased(pod) {
				nodeName = pod.Annotations[util.AssignedNodeAnnotations]
			}
			if nodeName == "" {
				nodeName = pod.Spec.NodeName
			}
			usage := overall[nodeName]
			if usage == nil || usage.Node == nil {
				continue
			}
			node := s.currentNode(nodeName, usage.Node)
			spid := node.Labels[util.SuperPodIDLabel]
			if _, requested := spids[spid]; !requested {
				continue
			}
			if anchoredSuperpods[key] == nil {
				anchoredSuperpods[key] = make(map[string]struct{})
				accountedPodsByTask[key] = make(map[string]*corev1.Pod)
			}
			anchoredSuperpods[key][spid] = struct{}{}
		}
	}

	for nodeID, usage := range overall {
		if usage == nil {
			continue
		}
		for _, nodeDevice := range usage.Devices.DeviceLists {
			if nodeDevice == nil || nodeDevice.Device == nil {
				continue
			}
			seenPods := make(map[string]struct{})
			for _, podInfo := range nodeDevice.Device.PodInfos {
				if podInfo == nil || podInfo.Pod == nil {
					continue
				}
				podKey := podInfo.Namespace + "/" + podInfo.Name
				if _, seen := seenPods[podKey]; seen {
					continue
				}
				seenPods[podKey] = struct{}{}
				key := superpodTaskKey{
					namespace: podInfo.Namespace,
					taskID:    podInfo.Labels[util.TaskIDLabel],
				}
				if key.taskID == "" || len(anchoredSuperpods[key]) == 0 {
					continue
				}
				if _, allocated := s.podManager.GetPod(podInfo.Pod); !allocated {
					// The owner of a reservation, it only joins its own superpods.
					spid := s.currentNode(nodeID, usage.Node).Labels[util.SuperPodIDLabel]
					if _, anchored := anchoredSuperpods[key][spid]; !anchored {
						continue
					}
				}
				hasAllocation := false
				for _, containers := range podInfo.Devices {
					for _, devices := range containers {
						for _, allocated := range devices {
							if allocated.UUID == nodeDevice.Device.ID {
								hasAllocation = true
								break
							}
						}
						if hasAllocation {
							break
						}
					}
					if hasAllocation {
						break
					}
				}
				if hasAllocation {
					accountedPodsByTask[key][podKey] = podInfo.Pod
				}
			}
		}
	}

	for key, superpods := range anchoredSuperpods {
		// Only a pod that holds devices proves an admission. A pod that skipped
		// the webhook can carry the annotation without ever being scheduled here.
		var recordedTotal int64
		for _, pod := range accountedPodsByTask[key] {
			if _, allocated := s.podManager.GetPod(pod); !allocated {
				continue
			}
			if total, ok := superpodAdmittedTotal(pod); ok {
				recordedTotal = max(recordedTotal, total)
			}
		}
		// Without a recorded total the task never passed superpod admission, so
		// remaining stays at or below zero and it reserves nothing.
		if desired := s.superpodControllerTotal(key, taskPods[key]); desired > 0 {
			// A finished Job pod or a scale down no longer needs its share.
			recordedTotal = min(recordedTotal, desired)
		}
		remaining := recordedTotal - int64(len(accountedPodsByTask[key]))
		if remaining <= 0 {
			continue
		}
		for spid := range superpods {
			reservations[spid] = saturatingAdd(reservations[spid], remaining)
		}
	}
	return reservations, nil
}

// superpodRackBoost is the score bonus same-rack nodes receive. It is
// chip-dependent, so it is overridable via the HAMI_SUPERPOD_RACK_BOOST
// environment variable. Defaults to util.Weight.
var superpodRackBoost = resolveSuperpodRackBoost()

// resolveSuperpodRackBoost reads the HAMI_SUPERPOD_RACK_BOOST environment
// variable and falls back to util.Weight when unset or invalid.
func resolveSuperpodRackBoost() float32 {
	raw := strings.TrimSpace(os.Getenv("HAMI_SUPERPOD_RACK_BOOST"))
	if raw != "" {
		if v, err := strconv.ParseFloat(raw, 32); err == nil && v > 0 {
			klog.V(2).InfoS("Superpod rack boost overridden",
				"value", float32(v), "source", "HAMI_SUPERPOD_RACK_BOOST")
			return float32(v)
		}
		klog.ErrorS(nil, "Invalid HAMI_SUPERPOD_RACK_BOOST, falling back to default",
			"value", raw, "default", float32(util.Weight))
	}
	return float32(util.Weight)
}

// applySuperpodRackBoost applies a rack preference to a node's base score.
//
//   - Anchored: nodes in racks where the task's pods already run get the full
//     bonus, added under binpack and capped under spread.
//   - Not anchored (first pod): nodes get a proportional bonus of
//     superpodRackBoost * rackFittingPods / maxRackFittingPods, where the
//     denominator is the largest fitting-pod count across all candidate
//     superpods. Under
//     spread, the boost is capped so positive scores stay positive and retain
//     their relative order; zero and negative scores still receive a bounded
//     rack preference.
//
// Nodes without a rackid label keep their base score.
func applySuperpodRackBoost(ctx *superpodContext, node *corev1.Node, nodeID string, baseScore float32, policy string) float32 {
	if ctx == nil {
		return baseScore
	}
	rack, ok := node.Labels[util.RackIDLabel]
	if !ok || rack == "" {
		return baseScore
	}

	if ctx.TaskAnchored {
		if _, ok := ctx.PreferredRacks[rack]; !ok {
			return baseScore
		}
		finalScore := applyRackBoostToScore(baseScore, superpodRackBoost, schedulerpolicy.NodePolicyUsesSpread(policy))
		klog.V(5).InfoS("Superpod rack boost applied (anchored)",
			"node", nodeID,
			"rack", rack,
			"baseScore", baseScore,
			"finalScore", finalScore)
		return finalScore
	}

	// First-pod mode: proportional bonus based on complete pods that fit in
	// the rack relative to the largest rack across all candidate superpods.
	spid, ok := node.Labels[util.SuperPodIDLabel]
	if !ok || spid == "" {
		return baseScore
	}
	rackPodsByRack, ok := ctx.RackFittingPods[spid]
	if !ok {
		klog.V(5).InfoS("Superpod rack boost skipped: no rack counts for superpod",
			"node", nodeID, "superpod", spid, "rack", rack)
		return baseScore
	}
	rackFittingPods := rackPodsByRack[rack]
	maxRackFittingPods := int64(0)
	for _, racks := range ctx.RackFittingPods {
		for _, fittingPods := range racks {
			if fittingPods > maxRackFittingPods {
				maxRackFittingPods = fittingPods
			}
		}
	}
	if maxRackFittingPods <= 0 {
		return baseScore
	}
	boost := superpodRackBoost * float32(rackFittingPods) / float32(maxRackFittingPods)
	finalScore := applyRackBoostToScore(baseScore, boost, schedulerpolicy.NodePolicyUsesSpread(policy))
	klog.V(5).InfoS("Superpod rack boost applied (first pod)",
		"node", nodeID,
		"superpod", spid,
		"rack", rack,
		"rackFittingPods", rackFittingPods,
		"maxRackFittingPods", maxRackFittingPods,
		"boost", boost,
		"baseScore", baseScore,
		"finalScore", finalScore)
	return finalScore
}

func applyRackBoostToScore(baseScore, boost float32, spread bool) float32 {
	if !spread {
		return baseScore + boost
	}
	if baseScore > 0 && boost > baseScore/2 {
		boost = baseScore / 2
	}
	return baseScore - boost
}
