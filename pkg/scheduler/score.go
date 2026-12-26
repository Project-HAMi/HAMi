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
	"cmp"
	"fmt"
	"maps"
	"math/bits"
	"slices"
	"sort"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/hygon"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func viewStatus(usage NodeUsage) {
	klog.V(5).Info("devices status")
	for _, val := range usage.Devices.DeviceLists {
		klog.V(5).InfoS("device status", "device id", val.Device.ID, "device detail", val)
	}
}

// deviceTypeMatches preserves HAMi's case-insensitive substring matching for
// mapping a registered request type to the corresponding node devices.
// Hygon keeps the request type "HCU" so existing allocation records stay on
// that device id. Prefixed models match the configured prefix.
func deviceTypeMatches(availableType, requestedType string) bool {
	if hygon.IsHygonRequest(requestedType) {
		return hygon.ModelMatchesPrefix(availableType)
	}
	return strings.Contains(strings.ToLower(availableType), strings.ToLower(requestedType))
}

func getNodeResources(list NodeUsage, t string) []*device.DeviceUsage {
	l := []*device.DeviceUsage{}
	for _, val := range list.Devices.DeviceLists {
		if deviceTypeMatches(val.Device.Type, t) {
			l = append(l, val.Device)
		}
	}
	return l
}

// Device IDs come from independent vendor registrations and are only unique
// within a backend. Keep the vendor in every scheduler lookup and usage key.
type deviceKey struct {
	vendor string
	id     string
}

func keyForDevice(d *device.DeviceUsage) deviceKey {
	vendor := d.DeviceVendor
	if vendor == "" {
		vendor = d.Type // Older node records may omit devicevendor.
	}
	return deviceKey{vendor: vendor, id: d.ID}
}

func matchesDevice(d *device.DeviceUsage, vendor, id string) bool {
	if d.ID != id {
		return false
	}
	if d.DeviceVendor != "" {
		return d.DeviceVendor == vendor
	}
	return deviceTypeMatches(d.Type, vendor)
}

func isMIGRequest(request device.ContainerDeviceRequest, devices []*device.DeviceUsage, pod *corev1.Pod) bool {
	if request.Type != nvidia.NvidiaGPUDevice {
		return false
	}
	if pod != nil {
		if mode, ok := pod.GetAnnotations()[nvidia.AllocateMode]; ok && !nvidia.MatchesOperatingMode(mode, nvidia.MigMode) {
			return false
		}
	}
	for _, dev := range devices {
		if dev.Mode == nvidia.MigMode {
			return true
		}
	}
	return false
}

func nodeDeviceBaseTypes(list policy.DeviceUsageList) map[string]struct{} {
	types := make(map[string]struct{})
	for _, dl := range list.DeviceLists {
		if dl.Device != nil {
			types[dl.Device.Type] = struct{}{}
		}
	}
	return types
}

func fitInDevices(node *NodeUsage, requests device.ContainerDeviceRequests, pod *corev1.Pod, nodeInfo *device.NodeInfo, devinput *device.PodDevices, weights util.DeviceScoringWeights) (bool, string) {
	// Compute scores for all devices based on the request.
	for index := range node.Devices.DeviceLists {
		node.Devices.DeviceLists[index].ComputeScore(requests, weights)
	}

	// Process each device type in the request.
	for _, k := range requests {
		sort.Sort(node.Devices)

		devPlugin, ok := device.GetDevices()[k.Type]
		if !ok {
			errMsg := "Device type not found"
			klog.ErrorS(nil, errMsg, "pod", klog.KObj(pod), "type", k.Type, "node", node.Node.Name)
			return false, errMsg
		}

		typeDevices := getNodeResources(*node, k.Type)
		if int(k.Nums) > len(typeDevices) && !isMIGRequest(k, typeDevices, pod) {
			klog.V(5).InfoS(common.NodeInsufficientDevice, "pod", klog.KObj(pod),
				"request devices nums", k.Nums, "node device nums (type)", len(typeDevices), "type", k.Type)
			// Report it in the same form every device backend uses. common.ParseReason
			// reads only "<count>/<total> <Reason>", so the bare constant this used to
			// return was dropped and the pod got no event naming why the node was rejected.
			return false, common.GenReason(map[string]int{common.NodeInsufficientDevice: len(typeDevices)}, int(k.Nums))
		}

		fit, tmpDevs, reason := devPlugin.Fit(typeDevices, k, pod, nodeInfo, devinput)
		if !fit {
			return false, reason
		}

		// Note: need idx to pass &tmpDevs[k.Type][idx] to AddResourceUsage
		for idx, val := range tmpDevs[k.Type] {
			targetIdx := -1
			for nidx, v := range node.Devices.DeviceLists {
				if matchesDevice(v.Device, k.Type, val.UUID) {
					targetIdx = nidx
					break
				}
			}
			if targetIdx == -1 {
				errMsg := fmt.Sprintf("Device with UUID %q not found on node %s after Fit", val.UUID, node.Node.Name)
				klog.ErrorS(nil, errMsg, "pod", klog.KObj(pod))
				return false, errMsg
			}
			d := node.Devices.DeviceLists[targetIdx].Device

			if err := devPlugin.AddResourceUsage(pod, d, &tmpDevs[k.Type][idx]); err != nil {
				klog.Errorf("AddResourceUsage failed for device %s: %v", d.ID, err)
				return false, fmt.Sprintf("AddResourceUsage failed for device %s: %v", d.ID, err)
			}
			klog.V(5).Infof("Allocated device %s: used=%d, cores=%d, mem=%d",
				d.ID, d.Used, d.Usedcores, d.Usedmem)
		}

		(*devinput)[k.Type] = append((*devinput)[k.Type], tmpDevs[k.Type])
	}
	return true, ""
}

// resolveNodeSchedulerPolicy returns the node scheduling policy to apply to
// task, preferring its NodeSchedulerPolicyAnnotationKey annotation over
// config.NodeSchedulerPolicy. An annotation that does not name a known policy
// is ignored with a warning, so the configured policy stands. The accepted
// value is trimmed, because NodeScoreList.Less compares the whole string.
func resolveNodeSchedulerPolicy(task *corev1.Pod) string {
	if task.GetAnnotations() != nil {
		if value, ok := task.GetAnnotations()[util.NodeSchedulerPolicyAnnotationKey]; ok {
			if util.IsValidNodeSchedulerPolicy(value) {
				return strings.TrimSpace(value)
			}
			klog.Warningf("ignoring unrecognized %s=%q on pod %s/%s, using configured policy %q",
				util.NodeSchedulerPolicyAnnotationKey, value, task.Namespace, task.Name, config.NodeSchedulerPolicy)
		}
	}
	return config.NodeSchedulerPolicy
}

// resolvePreferredSchedulingTerm returns the pod's preferred nodeAffinity
// terms, or nil when the pod declares none. Required terms are not returned:
// kube-scheduler already enforces them before calling the extender.
func resolvePreferredSchedulingTerm(task *corev1.Pod) []corev1.PreferredSchedulingTerm {
	if task.Spec.Affinity == nil || task.Spec.Affinity.NodeAffinity == nil {
		return nil
	}
	return task.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
}

// resolvePreferredNodeAffinity parses the pod's preferred nodeAffinity once per
// scheduling request. It returns nil when --node-affinity-score-weight is 0 or
// the pod has no usable preferred term, so scoreNode skips the bonus at no
// cost. Malformed terms are logged and dropped; the remaining valid terms are
// still returned.
//
// It is a separate function so calcScoreWithOptions assigns the result exactly
// once. A variable that is reassigned after its declaration is captured by
// reference in the per-node goroutine closure and escapes to the heap, which
// costs one allocation per call even when the feature is off.
func resolvePreferredNodeAffinity(task *corev1.Pod) *policy.PreferredNodeAffinity {
	if config.NodeAffinityScoreWeight == 0 {
		return nil
	}
	terms := resolvePreferredSchedulingTerm(task)
	if len(terms) == 0 {
		return nil
	}
	parsed, err := policy.NewPreferredNodeAffinity(terms)
	if err != nil {
		klog.Warningf("ignoring invalid preferred nodeAffinity terms on pod %s/%s: %v", task.Namespace, task.Name, err)
	}
	return parsed
}

// applyTaintTolerationScore penalizes candidate nodes for the PreferNoSchedule
// taints the pod does not tolerate. It runs after every node is scored because
// the penalty is normalized by the highest untolerated count among the nodes
// that fit, the same way kube-scheduler's TaintToleration plugin normalizes.
// Taints are read from the informer's copy of the node, so `kubectl taint`
// takes effect without waiting for a device handshake. It does nothing when
// --taint-toleration-score-weight is 0.
func (s *Scheduler) applyTaintTolerationScore(res *policy.NodeScoreList, task *corev1.Pod) {
	weight := config.TaintTolerationScoreWeight
	if weight == 0 || len(res.NodeList) == 0 {
		return
	}
	tolerations := policy.PreferNoScheduleTolerations(task.Spec.Tolerations)
	counts := make([]int, len(res.NodeList))
	maxCount := 0
	for i, ns := range res.NodeList {
		counts[i] = policy.CountIntolerablePreferNoScheduleTaints(s.currentNode(ns.NodeID, ns.Node), tolerations)
		maxCount = max(maxCount, counts[i])
	}
	if maxCount == 0 {
		return
	}
	for i, ns := range res.NodeList {
		ns.AddTaintTolerationScore(counts[i], maxCount, res.Policy, weight)
	}
}

type peakUsageSnapshot struct {
	used      int64
	usedcores int64
	usedmem   int64
	// mig preserves fragmented MIG placements. Used/cores/mem alone cannot
	// describe which slices are taken, so successive scoreNode calls on a
	// shared NodeUsage would otherwise reuse the same placement.
	mig []device.MigAllocation
}

func snapshotPeakUsage(devices policy.DeviceUsageList) map[deviceKey]peakUsageSnapshot {
	peakUsage := make(map[deviceKey]peakUsageSnapshot)
	for _, dl := range devices.DeviceLists {
		peakUsage[keyForDevice(dl.Device)] = peakUsageSnapshot{
			used:      dl.Device.Used,
			usedcores: dl.Device.Usedcores,
			usedmem:   dl.Device.Usedmem,
			mig:       slices.Clone(dl.Device.MigAllocationsInUse),
		}
	}
	return peakUsage
}

// peakCores merges the core usage of two scheduling phases on one device.
// Core-mask backends union the masks, since the phases can hold different
// core IDs. Other backends keep the larger count.
func peakCores(dev *device.DeviceUsage, a, b int64) int64 {
	if accounting, ok := device.GetDevices()[dev.DeviceVendor].(device.CoreMaskAccounting); ok {
		return accounting.AccumulateCores(a, b)
	}
	return max(a, b)
}

func updatePeakUsage(peakUsage map[deviceKey]peakUsageSnapshot, nodeCopy *NodeUsage) {
	for _, dl := range nodeCopy.Devices.DeviceLists {
		key := keyForDevice(dl.Device)
		p, ok := peakUsage[key]
		if !ok {
			peakUsage[key] = peakUsageSnapshot{
				used:      dl.Device.Used,
				usedcores: dl.Device.Usedcores,
				usedmem:   dl.Device.Usedmem,
				mig:       slices.Clone(dl.Device.MigAllocationsInUse),
			}
			continue
		}
		grew := false
		if dl.Device.Used > p.used {
			p.used = dl.Device.Used
			grew = true
		}
		prevCores := p.usedcores
		p.usedcores = peakCores(dl.Device, p.usedcores, dl.Device.Usedcores)
		if p.usedcores != prevCores {
			grew = true
		}
		if dl.Device.Usedmem > p.usedmem {
			p.usedmem = dl.Device.Usedmem
			grew = true
		}
		// Keep the MIG layout from the snapshot that raised occupancy, and
		// otherwise prefer denser placement sets from concurrent init peaks.
		if grew || len(dl.Device.MigAllocationsInUse) > len(p.mig) {
			p.mig = slices.Clone(dl.Device.MigAllocationsInUse)
		}
		peakUsage[key] = p
	}
}

func applyPeakUsage(node *NodeUsage, appNodeCopy *NodeUsage, peakUsage map[deviceKey]peakUsageSnapshot) {
	for _, dl := range node.Devices.DeviceLists {
		key := keyForDevice(dl.Device)
		var appDev *device.DeviceUsage
		for _, adl := range appNodeCopy.Devices.DeviceLists {
			if keyForDevice(adl.Device) == key {
				appDev = adl.Device
				break
			}
		}
		finalUsed := int64(0)
		finalCores := int64(0)
		finalMem := int64(0)
		var mig []device.MigAllocation
		if appDev != nil {
			finalUsed = appDev.Used
			finalCores = appDev.Usedcores
			finalMem = appDev.Usedmem
			mig = slices.Clone(appDev.MigAllocationsInUse)
		}
		if p, ok := peakUsage[key]; ok {
			if p.used > finalUsed {
				finalUsed = p.used
			}
			finalCores = peakCores(dl.Device, finalCores, p.usedcores)
			if p.usedmem > finalMem {
				finalMem = p.usedmem
			}
			// Init-container peaks live only in peakUsage; keep their MIG
			// occupancy when it is denser than the surviving app copy.
			if len(p.mig) > len(mig) {
				mig = slices.Clone(p.mig)
			}
		}
		dl.Device.Used = finalUsed
		dl.Device.Usedcores = finalCores
		dl.Device.Usedmem = finalMem
		dl.Device.MigAllocationsInUse = mig
	}
}

// fitInDevices keys rows by request type ("NVIDIA") while nodes may register model-specific types ("NVIDIA A100-SXM4-40GB"); union both so padding never drops fitted rows.
func allocationTypeKeys(resourceReqs device.PodDeviceRequests, baseTypes map[string]struct{}) map[string]struct{} {
	allocTypes := make(map[string]struct{}, len(baseTypes))
	for typ := range baseTypes {
		allocTypes[typ] = struct{}{}
	}
	for _, ctrReqs := range resourceReqs {
		for _, req := range ctrReqs {
			allocTypes[req.Type] = struct{}{}
		}
	}
	return allocTypes
}

func sidecarInitIndexes(task *corev1.Pod) map[int]struct{} {
	idx := make(map[int]struct{})
	for i := range task.Spec.InitContainers {
		if util.IsSidecarContainer(&task.Spec.InitContainers[i]) {
			idx[i] = struct{}{}
		}
	}
	return idx
}

func allocateInitContainers(appNodeCopy *NodeUsage, nodeID string, resourceReqs device.PodDeviceRequests, task *corev1.Pod, nodeInfo *device.NodeInfo, allocTypes map[string]struct{}, sidecarIdx map[int]struct{}, numInitContainers int, peakUsage map[deviceKey]peakUsageSnapshot, weights util.DeviceScoringWeights) (device.PodDevices, bool, string) {
	initAllocs := make(device.PodDevices)

	for i, req := range resourceReqs {
		if i >= numInitContainers {
			break
		}
		if len(req) == 0 {
			for typ := range allocTypes {
				initAllocs[typ] = append(initAllocs[typ], device.ContainerDevices{})
			}
			continue
		}
		if _, isSidecar := sidecarIdx[i]; isSidecar {
			fit, reason := fitInDevices(appNodeCopy, req, task, nodeInfo, &initAllocs, weights)
			if !fit {
				klog.V(4).InfoS("Sidecar container does not fit",
					"pod", klog.KObj(task), "node", nodeID, "containerIndex", i, "reason", reason)
				return nil, false, reason
			}
			updatePeakUsage(peakUsage, appNodeCopy)
		} else {
			nodeCopy := appNodeCopy.DeepCopy()
			fit, reason := fitInDevices(nodeCopy, req, task, nodeInfo, &initAllocs, weights)
			if !fit {
				klog.V(4).InfoS("Init container does not fit",
					"pod", klog.KObj(task), "node", nodeID, "containerIndex", i, "reason", reason)
				return nil, false, reason
			}
			updatePeakUsage(peakUsage, nodeCopy)
		}
		for typ := range allocTypes {
			if len(initAllocs[typ]) == i {
				initAllocs[typ] = append(initAllocs[typ], device.ContainerDevices{})
			}
		}
	}
	return initAllocs, true, ""
}

func allocateAppContainers(score *policy.NodeScore, appNodeCopy *NodeUsage, resourceReqs device.PodDeviceRequests, task *corev1.Pod, nodeInfo *device.NodeInfo, allocTypes map[string]struct{}, numInitContainers int, nodeID string, weights util.DeviceScoringWeights) (string, bool) {
	appIndex := 0
	for ctrid, n := range resourceReqs {
		if ctrid < numInitContainers {
			continue
		}
		sums := 0
		for _, k := range n {
			sums += int(k.Nums)
		}
		if sums == 0 {
			for typ := range allocTypes {
				score.Devices[typ] = append(score.Devices[typ], device.ContainerDevices{})
			}
			appIndex++
			continue
		}
		fit, reason := fitInDevices(appNodeCopy, n, task, nodeInfo, &score.Devices, weights)
		if !fit {
			klog.V(4).InfoS(common.NodeUnfitPod, "pod", klog.KObj(task), "node", nodeID, "reason", reason)
			return reason, false
		}
		for typ := range allocTypes {
			if len(score.Devices[typ]) == numInitContainers+appIndex {
				score.Devices[typ] = append(score.Devices[typ], device.ContainerDevices{})
			}
		}
		appIndex++
	}
	return "", true
}

// retryAppContainers tries the larger explicit memory requests first after the
// normal placement fails. Only ordinary NVIDIA app containers are eligible:
// their quota usage is independent of app order and Fit changes only the copy
// of node usage. Init phases and other device modes need their own semantics.
func retryAppContainers(node *NodeUsage, resourceReqs device.PodDeviceRequests, task *corev1.Pod, nodeInfo *device.NodeInfo, allocTypes map[string]struct{}, nodeID string, weights util.DeviceScoringWeights) (*NodeUsage, device.PodDevices, bool) {
	if task == nil || len(task.Spec.InitContainers) != 0 || len(resourceReqs) != len(task.Spec.Containers) || len(resourceReqs) < 2 {
		return nil, nil, false
	}
	if _, ok := device.GetDevices()[nvidia.NvidiaGPUDevice].(*nvidia.NvidiaGPUDevices); !ok {
		return nil, nil, false
	}
	if util.PolicyContains(util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, task), util.GPUSchedulerPolicyTopology) {
		return nil, nil, false
	}
	for _, dl := range node.Devices.DeviceLists {
		if dl.Device != nil && matchesDevice(dl.Device, nvidia.NvidiaGPUDevice, dl.Device.ID) && dl.Device.Mode != nvidia.HamiCoreMode {
			return nil, nil, false
		}
	}
	order := make([]int, len(resourceReqs))
	for i, requests := range resourceReqs {
		order[i] = i
		if len(requests) == 0 {
			continue
		}
		req, ok := requests[nvidia.NvidiaGPUDevice]
		if !ok || len(requests) != 1 || req.Type != nvidia.NvidiaGPUDevice || req.Nums != 1 || req.Memreq <= 0 || req.MemPercentagereq != 101 {
			return nil, nil, false
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(resourceReqs[b][nvidia.NvidiaGPUDevice].Memreq, resourceReqs[a][nvidia.NvidiaGPUDevice].Memreq)
	})
	changed := false
	requests := make(device.PodDeviceRequests, len(order))
	for i, original := range order {
		requests[i] = resourceReqs[original]
		changed = changed || i != original
	}
	if !changed {
		return nil, nil, false
	}
	trial := node.DeepCopy()
	score := policy.NodeScore{Devices: make(device.PodDevices)}
	if _, fit := allocateAppContainers(&score, trial, requests, task, nodeInfo, allocTypes, 0, nodeID, weights); !fit {
		return nil, nil, false
	}
	for typ, rows := range score.Devices {
		if len(rows) != len(order) {
			return nil, nil, false
		}
		original := make(device.PodSingleDevice, len(rows))
		for i, index := range order {
			original[index] = rows[i]
		}
		score.Devices[typ] = original
	}
	return trial, score.Devices, true
}

// neuronReservedCores counts the core identities reserved after Fit resolves
// the node's geometry, using the same accounting as the pod and quota caches.
func neuronReservedCores(pod *corev1.Pod, allocations device.PodSingleDevice) int64 {
	if len(allocations) == 0 {
		return 0
	}
	reserved := device.CollapseInitContainerUsage(pod, device.PodDevices{awsneuron.AWSNeuronDevice: allocations})
	var cores int64
	for _, containerDevices := range reserved[awsneuron.AWSNeuronDevice] {
		for _, allocation := range containerDevices {
			cores += int64(bits.OnesCount32(uint32(allocation.Usedcores)))
		}
	}
	return cores
}

// currentNode returns the informer's copy of the node, whose labels track
// `kubectl label` immediately, and falls back to the cached copy otherwise.
func (s *Scheduler) currentNode(nodeID string, cached *corev1.Node) *corev1.Node {
	if s.nodeLister == nil {
		return cached
	}
	if n, err := s.nodeLister.Get(nodeID); err == nil {
		return n
	}
	return cached
}

type nodeScoreResult struct {
	score  *policy.NodeScore
	reason string
	err    error
}

func (s *Scheduler) scoreNode(nodeID string, node *NodeUsage, resourceReqs device.PodDeviceRequests, task *corev1.Pod, userNodePolicy string, pref *policy.PreferredNodeAffinity, weights util.DeviceScoringWeights) nodeScoreResult {
	viewStatus(*node)

	nodeInfo := node.NodeInfo
	if nodeInfo == nil {
		var err error
		nodeInfo, err = s.GetNode(nodeID)
		if err != nil {
			klog.ErrorS(err, "Failed to get node", "nodeID", nodeID)
			return nodeScoreResult{reason: fmt.Sprintf("failed to fetch node info: %v", err), err: err}
		}
	}

	baseTypes := nodeDeviceBaseTypes(node.Devices)
	allocTypes := allocationTypeKeys(resourceReqs, baseTypes)
	peakUsage := snapshotPeakUsage(node.Devices)
	numInitContainers := len(task.Spec.InitContainers)
	sidecarIdx := sidecarInitIndexes(task)

	appNodeCopy := node.DeepCopy()

	score := policy.NodeScore{
		NodeID:  nodeID,
		Node:    node.Node,
		Devices: make(device.PodDevices),
		Score:   0,
	}
	score.ComputeDefaultScore(appNodeCopy.Devices)
	snapshot := score.SnapshotDevice(appNodeCopy.Devices)

	if numInitContainers > 0 {
		allocs, fit, reason := allocateInitContainers(appNodeCopy, nodeID, resourceReqs, task, nodeInfo, allocTypes, sidecarIdx, numInitContainers, peakUsage, weights)
		if !fit {
			return nodeScoreResult{reason: reason}
		}
		// Seed init/sidecar rows so app-phase Fit sees concurrent sidecar
		// usage and so row indices match the pod spec. Ordinary init rows
		// stay present for the annotation layout; Fit skips them when
		// computing live occupancy.
		for devType, initConList := range allocs {
			score.Devices[devType] = append(device.PodSingleDevice{}, initConList...)
		}
	}

	if reason, fit := allocateAppContainers(&score, appNodeCopy, resourceReqs, task, nodeInfo, allocTypes, numInitContainers, nodeID, weights); !fit {
		var retried bool
		appNodeCopy, score.Devices, retried = retryAppContainers(node, resourceReqs, task, nodeInfo, allocTypes, nodeID, weights)
		if !retried {
			return nodeScoreResult{reason: reason}
		}
	}
	if cores := neuronReservedCores(task, score.Devices[awsneuron.AWSNeuronDevice]); cores > 0 &&
		!s.quotaManager.FitQuotaForPod(task, 0, cores, awsneuron.AWSNeuronDevice) {
		return nodeScoreResult{reason: common.GenReason(map[string]int{common.ResourceQuotaNotFit: 1}, 1)}
	}

	applyPeakUsage(node, appNodeCopy, peakUsage)

	score.OverrideScore(snapshot, userNodePolicy)
	if pref != nil {
		score.Node = s.currentNode(nodeID, node.Node)
	}
	score.AddNodeAffinityScore(pref, userNodePolicy, config.NodeAffinityScoreWeight)
	klog.V(4).InfoS(common.NodeFitPod, "pod", klog.KObj(task), "node", nodeID, "score", score.Score)

	return nodeScoreResult{score: &score}
}

func (s *Scheduler) recordFilteringFailures(task *corev1.Pod, failureReason map[string][]string) {
	for reasonType, failureNodes := range failureReason {
		sort.Strings(failureNodes)
		reason := fmt.Errorf("%d nodes %s(%s)", len(failureNodes), reasonType, strings.Join(failureNodes, ","))
		s.recordScheduleFilterResultEvent(task, EventReasonFilteringFailed, "", reason)
	}
}

func (s *Scheduler) calcScore(nodes *map[string]*NodeUsage, resourceReqs device.PodDeviceRequests, task *corev1.Pod, failedNodes map[string]string) (*policy.NodeScoreList, error) {
	return s.calcScoreWithOptions(nodes, resourceReqs, task, failedNodes, true, false)
}

func (s *Scheduler) calcScoreWithOptions(nodes *map[string]*NodeUsage, resourceReqs device.PodDeviceRequests, task *corev1.Pod, failedNodes map[string]string, recordEvents bool, detailedFailureReason bool) (*policy.NodeScoreList, error) {
	deviceScoringWeights, err := util.GetDeviceScoringWeightsByPod(task)
	if err != nil {
		return nil, err
	}

	pref := resolvePreferredNodeAffinity(task)
	userNodePolicy := resolveNodeSchedulerPolicy(task)
	res := policy.NodeScoreList{
		Policy:   userNodePolicy,
		NodeList: make([]*policy.NodeScore, 0),
	}

	failureReason := make(map[string][]string)
	superpodCtx := s.prepareSuperpodContext(task, userNodePolicy)
	// Only a pod under the superpod policy needs the list of nodes offered to
	// the filter, so other pods do not pay for it.
	var candidates []string
	if superpodCtx != nil {
		candidates = slices.Collect(maps.Keys(*nodes))
	}
	if err := s.applySuperpodFilter(superpodCtx, task, nodes, failedNodes); err != nil {
		return nil, err
	}
	// The superpod filter rejects nodes before scoreNode runs, so add its
	// reasons here to have them in the FilteringFailed event too.
	for _, nodeID := range candidates {
		if _, kept := (*nodes)[nodeID]; kept {
			continue
		}
		for reasonType := range common.ParseReason(failedNodes[nodeID]) {
			failureReason[reasonType] = append(failureReason[reasonType], nodeID)
		}
	}
	if superpodCtx != nil {
		res.SuperpodTotal = superpodCtx.totalPods
	}

	// Soft/hard topology rules for this pod. The plan is nil, and both calls
	// then do nothing, unless the pod opted in and belongs to a group.
	topoPlan := s.topologyPlanFor(task)
	s.applyTopologyFilter(topoPlan, task, nodes, failedNodes, recordEvents)
	// claimLease is separate from recordEvents inside the gang filter. Live
	// Filter is currently the only caller with recordEvents=true; simulation
	// and preemption keep both false so they never write Domain Lease claims.
	if err := s.applyTopologyGangFilter(topoPlan, task, resourceReqs, nodes, failedNodes, recordEvents, recordEvents); err != nil {
		// Waiting for gang members is retryable. Returning it here keeps the
		// candidate nodes out of FailedNodes.
		return nil, err
	}

	wg := sync.WaitGroup{}
	fitNodesMutex := sync.Mutex{}
	failedNodesMutex := sync.Mutex{}
	errCh := make(chan error, len(*nodes))

	for nodeID, node := range *nodes {
		wg.Add(1)
		go func(nodeID string, node *NodeUsage) {
			defer wg.Done()

			result := s.scoreNode(nodeID, node, resourceReqs, task, userNodePolicy, pref, deviceScoringWeights)

			switch {
			case result.err != nil:
				failedNodesMutex.Lock()
				failedNodes[nodeID] = result.reason
				failedNodesMutex.Unlock()
				errCh <- result.err

			case result.score == nil:
				failedNodesMutex.Lock()
				failedNodes[nodeID] = result.reason
				for reasonType := range common.ParseReason(result.reason) {
					failureReason[reasonType] = append(failureReason[reasonType], nodeID)
				}
				failedNodesMutex.Unlock()

			default:
				if superpodCtx != nil {
					currentNode := s.currentNode(nodeID, node.Node)
					result.score.Score = applySuperpodRackBoost(superpodCtx, currentNode, nodeID, result.score.Score, userNodePolicy)
				}
				fitNodesMutex.Lock()
				res.NodeList = append(res.NodeList, result.score)
				fitNodesMutex.Unlock()
			}
		}(nodeID, node)
	}
	wg.Wait()
	close(errCh)

	s.applyTaintTolerationScore(&res, task)
	s.applyTopologyScore(topoPlan, task, &res)

	if recordEvents && len(res.NodeList) == 0 {
		s.recordFilteringFailures(task, failureReason)
	}

	var errorsSlice []error
	for e := range errCh {
		errorsSlice = append(errorsSlice, e)
	}
	return &res, utilerrors.NewAggregate(errorsSlice)
}
