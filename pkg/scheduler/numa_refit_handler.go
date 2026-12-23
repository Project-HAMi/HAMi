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

package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/metrics"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// getPod fetches the latest pod state directly from the API server to ensure
// the refit uses current annotations and resourceVersion rather than potentially
// stale informer cache state. Also a test seam.
var getPod = func(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	ctx, cancel := context.WithTimeout(ctx, refitGetTimeout)
	defer cancel()
	return client.GetClient().CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

// patchPodAnnotations patches only the given annotations, with the pod's
// resourceVersion as a precondition so a stale refit cannot overwrite a
// newer update to the same annotations (for example Allocate consuming a
// to-allocate entry). Conflicts fail the refit; there is no retry with
// cached values. Also a test seam.
var patchPodAnnotations = func(ctx context.Context, pod *corev1.Pod, annotations map[string]string) error {
	metadata := map[string]any{"annotations": annotations}
	if pod.ResourceVersion != "" {
		metadata["resourceVersion"] = pod.ResourceVersion
	}
	payload, err := json.Marshal(map[string]any{"metadata": metadata})
	if err != nil {
		return err
	}
	// The refit holds the allocation lock that Filter also takes, so this
	// call must not block scheduling on an unreachable API server. The
	// device plugin gives up after numaRefitTimeout anyway.
	ctx, cancel := context.WithTimeout(ctx, refitPatchTimeout)
	defer cancel()
	_, err = client.GetClient().CoreV1().Pods(pod.Namespace).
		Patch(ctx, pod.Name, k8stypes.MergePatchType, payload, metav1.PatchOptions{})
	return err
}

// maxAllowedDeviceUUIDs bounds the allowed set a refit request may carry.
const maxAllowedDeviceUUIDs = 512

// refitGetTimeout and refitPatchTimeout bound the live pod fetch and annotation
// patch. Together they fit within the device plugin's 2-second refit budget
// (numaRefitTimeout) so an unreachable or slow API server cannot hold the
// allocation lock against concurrent Filter calls indefinitely.
const (
	refitGetTimeout   = 1 * time.Second
	refitPatchTimeout = 1 * time.Second
)

// RefitNumaAllocation moves one container's device reservation onto a device
// from the caller-supplied allowed set, re-running the pod's normal
// policy-chain fit restricted to that set. The device plugin calls it (via
// the /refit route) when kubelet's Topology Manager restricted an allocation
// to replicas of devices the scheduler did not annotate; see issue #2080.
//
// The scheduler stays authoritative: the refit runs the same fit and
// capacity checks as scheduling, patches hami.io/vgpu-devices-to-allocate
// and hami.io/vgpu-devices-allocated together in one merge patch, and only
// then moves the in-memory reservation. Failures are reported in-band and
// leave both annotations and accounting untouched.
//
// ctx is the HTTP request context; it is propagated into the TokenReview so
// client disconnection or a timeout cancels the authentication call.
// token is the bearer token the caller presented (from the request's
// Authorization header, see routes.NumaRefit); it must belong to the
// device-plugin pod running on req.NodeName, see issue #2878.
func (s *Scheduler) RefitNumaAllocation(ctx context.Context, req device.NumaRefitRequest, token string) device.NumaRefitResponse {
	if err := s.authenticateRefitCaller(ctx, token, req.NodeName); err != nil {
		return numaRefitFailure(nil, "refit request failed caller authentication: %v", err)
	}
	if req.PodUID == "" || req.PodNamespace == "" || req.PodName == "" || req.NodeName == "" {
		return numaRefitFailure(nil, "incomplete refit request: pod UID, namespace, name, and node are required")
	}
	if len(req.AllowedDeviceUUIDs) == 0 {
		return numaRefitFailure(nil, "refit request carries an empty allowed device set")
	}
	if len(req.AllowedDeviceUUIDs) > maxAllowedDeviceUUIDs {
		return numaRefitFailure(nil, "refit request carries %d allowed devices, limit is %d", len(req.AllowedDeviceUUIDs), maxAllowedDeviceUUIDs)
	}
	_, ok := device.GetDevices()[req.DeviceType]
	if !ok {
		return numaRefitFailure(nil, "unknown device type %q", req.DeviceType)
	}
	// HAMi's type matching is substring based, so a refit for one type could
	// restrict sibling types whose names contain it. Only the NVIDIA plugin
	// sends refits today; widening this needs exact type identity first.
	if req.DeviceType != nvidia.NvidiaGPUDevice {
		return numaRefitFailure(nil, "device type %q is not supported by the NUMA refit yet", req.DeviceType)
	}

	// Outcomes from here on are counted in the allocation metrics under the
	// refit phase. Refusals above are not: an unauthenticated caller could
	// drive them, and the device type is not validated before this point.
	refuse := func(pod *corev1.Pod, reason metrics.SchedulerFailureReason, format string, args ...any) device.NumaRefitResponse {
		s.GetAllocationMetrics().ObserveAllocationFailure("refit", req.DeviceType, reason)
		if pod == nil {
			return numaRefitFailure(nil, format, args...)
		}
		return s.numaRefitFailureEvent(pod, format, args...)
	}

	s.allocLock.Lock()
	defer s.allocLock.Unlock()

	key := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: k8stypes.UID(req.PodUID)}}
	pi, ok := s.podManager.GetPod(key)
	if !ok {
		return refuse(nil, metrics.FailureReasonLookup, "pod %s is not tracked by the scheduler", req.PodUID)
	}
	pod := pi.Pod
	if pod.Namespace != req.PodNamespace || pod.Name != req.PodName {
		return refuse(nil, metrics.FailureReasonIdentity, "pod %s does not match %s/%s", req.PodUID, req.PodNamespace, req.PodName)
	}
	if pi.NodeID != req.NodeName {
		return refuse(pod, metrics.FailureReasonIdentity, "pod %s/%s is tracked on node %s, not %s", pod.Namespace, pod.Name, pi.NodeID, req.NodeName)
	}

	livePod, err := getPod(ctx, req.PodNamespace, req.PodName)
	if err != nil {
		return refuse(pod, metrics.FailureReasonLookup, "cannot fetch live pod from API server: %v", err)
	}
	if livePod.UID != k8stypes.UID(req.PodUID) {
		return refuse(pod, metrics.FailureReasonIdentity, "live pod UID %s does not match requested UID %s", livePod.UID, req.PodUID)
	}
	pod = livePod

	name, ok := containerNameAt(pod, req.ContainerIndex)
	if !ok {
		return refuse(pod, metrics.FailureReasonIdentity, "container index %d is outside the pod's containers", req.ContainerIndex)
	}
	if req.ContainerName != "" && name != req.ContainerName {
		return refuse(pod, metrics.FailureReasonIdentity, "container index %d is %q, not %q", req.ContainerIndex, name, req.ContainerName)
	}

	// Per-container state comes from the annotations: podManager stores
	// init-collapsed aggregates whose entries do not map to container
	// positions. The refit only applies while this container's allocation is
	// still pending: a blank to-allocate entry means Allocate consumed it.
	toAllocate, err := device.DecodePodDevices(device.InRequestDevices, pod.Annotations)
	if err != nil {
		return refuse(pod, metrics.FailureReasonInternal, "cannot decode pending allocation annotation: %v", err)
	}
	allocated, err := device.DecodePodDevices(device.SupportDevices, pod.Annotations)
	if err != nil {
		return refuse(pod, metrics.FailureReasonInternal, "cannot decode allocated annotation: %v", err)
	}
	pendingSingle := toAllocate[req.DeviceType]
	allocatedSingle := allocated[req.DeviceType]
	if req.ContainerIndex < 0 || req.ContainerIndex >= len(pendingSingle) || len(pendingSingle[req.ContainerIndex]) == 0 {
		return refuse(pod, metrics.FailureReasonLookup, "container %d has no pending %s allocation to refit", req.ContainerIndex, req.DeviceType)
	}
	if req.ContainerIndex >= len(allocatedSingle) || len(allocatedSingle[req.ContainerIndex]) == 0 {
		return refuse(pod, metrics.FailureReasonLookup, "container %d has no recorded %s allocation", req.ContainerIndex, req.DeviceType)
	}
	current := allocatedSingle[req.ContainerIndex]

	// req.ContainerIndex is the position in the annotation as written, which
	// the patch below and the refit-write record keep. An annotation written
	// before v2.9.0 has no init container slots, so the accounting checks use
	// an aligned copy and the target's position in it.
	aligned := allocated.DeepCopy()
	device.AlignLegacyInitSlots(pod, aligned)
	alignedIndex := req.ContainerIndex + len(aligned[req.DeviceType]) - len(allocatedSingle)

	allowed := make(map[string]struct{}, len(req.AllowedDeviceUUIDs))
	for _, id := range req.AllowedDeviceUUIDs {
		allowed[id] = struct{}{}
	}
	alreadyAllowed := true
	for _, d := range current {
		if _, ok := allowed[d.UUID]; !ok {
			alreadyAllowed = false
			break
		}
	}
	if alreadyAllowed {
		// Nothing moves, so this is not counted as a refit allocation.
		return device.NumaRefitResponse{Succeeded: true, ContainerDevices: device.EncodeContainerDevices(current)}
	}
	// A fit request carries one memory/core amount for all requested
	// devices, so a reservation with differing per-device amounts (possible
	// with percentage requests on mixed GPUs) cannot be re-fit faithfully:
	// replaying current[0] would rewrite the other devices' accounting.
	for _, d := range current[1:] {
		if d.Usedmem != current[0].Usedmem || d.Usedcores != current[0].Usedcores {
			return refuse(pod, metrics.FailureReasonNoFit, "container %d reserves differing amounts per device; the refit does not support heterogeneous reservations", req.ContainerIndex)
		}
	}

	nodeNames := []string{req.NodeName}
	podsInfo := s.podManager.ListPodsInfoForNodes(&nodeNames)
	mode, err := util.GetNumaAlignmentModeByPod(pod)
	if err != nil {
		return refuse(pod, metrics.FailureReasonInternal, "invalid NUMA alignment mode: %v", err)
	}
	if mode == util.NumaAlignmentStrict {
		// Strict refits fail the pod, so account for devices planned for
		// nominated pods the same way Filter does. Best-effort refits keep
		// kubelet's own selection on failure and must not leave accounting
		// on a different device from the one the container uses.
		podsInfo = append(podsInfo, s.nominatedReservations(pod)...)
	}

	nodeUsageMap, _, failedNodes, err := s.nodesUsageFrom(&nodeNames, pod, podsInfo, nil)
	if err != nil {
		return refuse(pod, metrics.FailureReasonInternal, "cannot compute node usage: %v", err)
	}
	nodeUsage, ok := (*nodeUsageMap)[req.NodeName]
	if !ok {
		return refuse(pod, metrics.FailureReasonLookup, "node %s unavailable: %s", req.NodeName, failedNodes[req.NodeName])
	}
	for _, deviceList := range nodeUsage.Devices.DeviceLists {
		if _, ok := allowed[deviceList.Device.ID]; ok && deviceList.Device.Mode == nvidia.MigMode {
			return refuse(pod, metrics.FailureReasonNoFit, "allowed device %s is in MIG mode; the NUMA refit does not support MIG", deviceList.Device.ID)
		}
	}
	// The snapshot contains this pod's phase-collapsed reservation. Prepare
	// each allowed candidate so adding the moved container produces the same
	// effective usage as normal scheduling (for example max(init, app), not
	// init+app, for a non-sidecar init container).
	preparePhaseAwareRefitUsage(nodeUsage, pod, pi.Devices, aligned, req.DeviceType, alignedIndex, current[0].Usedmem, current[0].Usedcores, allowed, pi.InitContainerResourceReleased)

	weights, err := util.GetDeviceScoringWeightsByPod(pod)
	if err != nil {
		return refuse(pod, metrics.FailureReasonInternal, "invalid device scoring weights: %v", err)
	}

	// Seed the fit with the pod's other container allocations so exclusivity
	// and custom filter rules see them, and release the pod's quota usage so
	// the namespace quota check does not count the pod against itself.
	devinput := device.PodDevices{}
	for deviceType, single := range aligned {
		for containerIndex, containerDevices := range single {
			if deviceType == req.DeviceType && containerIndex == alignedIndex {
				continue
			}
			if len(containerDevices) == 0 {
				continue
			}
			devinput[deviceType] = append(devinput[deviceType], containerDevices)
		}
	}
	seeded := len(devinput[req.DeviceType])
	s.quotaManager.RmUsage(pod, pi.Devices)
	failWithQuotaRestore := func(reason metrics.SchedulerFailureReason, format string, args ...any) device.NumaRefitResponse {
		s.quotaManager.AddUsage(pod, pi.Devices)
		return refuse(pod, reason, format, args...)
	}

	// Preserve the reservation's accounted amounts; only the device moves.
	requests := device.ContainerDeviceRequests{req.DeviceType: {
		Nums:     int64(len(current)),
		Type:     req.DeviceType,
		Memreq:   current[0].Usedmem,
		Coresreq: current[0].Usedcores,
	}}
	fit, reason := fitInRestrictedDevices(nodeUsage, requests, req.DeviceType, req.AllowedDeviceUUIDs, pod, nodeUsage.NodeInfo, &devinput, weights)
	if !fit {
		return failWithQuotaRestore(metrics.FailureReasonNoFit, "no allowed device fits: %s", reason)
	}
	selected := devinput[req.DeviceType]
	if len(selected) != seeded+1 || len(selected[seeded]) != len(current) {
		return failWithQuotaRestore(metrics.FailureReasonInternal, "restricted fit selected %d container sets, want %d with %d devices", len(selected), seeded+1, len(current))
	}
	newDevices := selected[seeded]

	// The restricted fit seeds only non-empty, non-target allocations, so its
	// quota check cannot preserve the container indexes used to distinguish init
	// and app usage. Validate the selected devices at the container positions
	// of the aligned layout before changing annotations or cached accounting.
	refitted := append(device.PodSingleDevice{}, aligned[req.DeviceType]...)
	refitted[alignedIndex] = newDevices
	hypothetical := make(device.PodDevices, len(aligned))
	maps.Copy(hypothetical, aligned)
	hypothetical[req.DeviceType] = refitted
	var quotaMem, quotaCores int64
	for _, ctrDevs := range effectivePodDeviceUsage(pod, hypothetical, pi.InitContainerResourceReleased)[req.DeviceType] {
		for _, d := range ctrDevs {
			quotaMem += d.Usedmem
			quotaCores += d.Usedcores
		}
	}
	if !s.quotaManager.FitQuotaForPod(pod, quotaMem, quotaCores, req.DeviceType) {
		return failWithQuotaRestore(metrics.FailureReasonNoFit, "refit would exceed the %s resource quota in namespace %s", req.DeviceType, pod.Namespace)
	}

	// Patch both annotations by replacing only this container's entry inside
	// the current raw values: entries Allocate already consumed stay blank,
	// the separator layout survives byte for byte, and a scheduler restart
	// rebuilds accounting onto the refitted device.
	pendingValue, err := replaceContainerDeviceEntry(pod.Annotations[device.InRequestDevices[req.DeviceType]], req.ContainerIndex, newDevices)
	if err != nil {
		return failWithQuotaRestore(metrics.FailureReasonInternal, "cannot rewrite pending allocation annotation: %v", err)
	}
	allocatedValue, err := replaceContainerDeviceEntry(pod.Annotations[device.SupportDevices[req.DeviceType]], req.ContainerIndex, newDevices)
	if err != nil {
		return failWithQuotaRestore(metrics.FailureReasonInternal, "cannot rewrite allocated annotation: %v", err)
	}
	annotations := map[string]string{
		device.InRequestDevices[req.DeviceType]: pendingValue,
		device.SupportDevices[req.DeviceType]:   allocatedValue,
	}
	if err := patchPodAnnotations(ctx, pod, annotations); err != nil {
		patchReason := metrics.FailureReasonAnnotationPatch
		if apierrors.IsConflict(err) {
			patchReason = metrics.FailureReasonConflict
		}
		return failWithQuotaRestore(patchReason, "cannot patch pod annotations: %v", err)
	}

	// Rebuild the in-memory reservation from the patched annotations exactly
	// like the informer's add path does, so cached accounting and the
	// durable record cannot drift apart.
	patchedAnnotations := make(map[string]string, len(pod.Annotations)+len(annotations))
	maps.Copy(patchedAnnotations, pod.Annotations)
	maps.Copy(patchedAnnotations, annotations)
	if rawDevices, decodeErr := device.DecodePodDevices(device.SupportDevices, patchedAnnotations); decodeErr == nil {
		device.AlignLegacyInitSlots(pod, rawDevices)
		// Mirror whichever accounting shape the pod already has: once the
		// init-container usage has been released, collapsing again would
		// re-inflate the reservation back to the init peak, the same hazard
		// PodManager.AddPod guards against on a re-add.
		effective := effectivePodDeviceUsage(pod, rawDevices, pi.InitContainerResourceReleased)
		if _, ok := s.podManager.ReplacePodDevices(key, effective, rawDevices); ok {
			s.quotaManager.AddUsage(pod, effective)
			s.recordRefitWrite(key.UID, req.DeviceType, req.ContainerIndex, current)
		} else {
			// Pod removals take allocLock, so the pod cannot leave the cache
			// while the refit holds it. This only guards against a future
			// caller that removes pods without the lock.
			klog.InfoS("pod left the scheduler cache during NUMA refit; annotations remain authoritative", "pod", klog.KObj(pod))
		}
	} else {
		s.quotaManager.AddUsage(pod, pi.Devices)
		klog.ErrorS(decodeErr, "cannot rebuild accounting from patched annotations; keeping previous usage", "pod", klog.KObj(pod))
	}

	message := fmt.Sprintf("NUMA refit moved container %d from %s to %s", req.ContainerIndex, containerDeviceIDs(current), containerDeviceIDs(newDevices))
	klog.InfoS(message, "pod", klog.KObj(pod), "node", req.NodeName)
	s.recordNumaRefitResultEvent(pod, message, nil)
	s.GetAllocationMetrics().ObserveAllocation("refit", req.DeviceType)
	return device.NumaRefitResponse{Succeeded: true, ContainerDevices: device.EncodeContainerDevices(newDevices)}
}

// refitWriteSettle is how long a refit skips updates that still show the
// old devices.
const refitWriteSettle = time.Minute

// refitWrite is a NUMA refit this replica made: the container, the devices
// it replaced, and when.
type refitWrite struct {
	deviceType     string
	containerIndex int
	replaced       []string
	at             time.Time
}

// predates reports whether an update is older than the refit: the container
// still has the replaced devices.
func (w refitWrite) predates(allocated device.PodDevices) bool {
	single := allocated[w.deviceType]
	if w.containerIndex >= len(single) {
		return false
	}
	return slices.Equal(containerDeviceIDs(single[w.containerIndex]), w.replaced)
}

// recordRefitWrite remembers a refit until the informer shows a newer state.
// See syncAllocationLocked. Callers hold allocLock.
func (s *Scheduler) recordRefitWrite(uid k8stypes.UID, deviceType string, containerIndex int, replaced device.ContainerDevices) {
	if s.refitWrites == nil {
		s.refitWrites = make(map[k8stypes.UID]refitWrite)
	}
	s.refitWrites[uid] = refitWrite{deviceType: deviceType, containerIndex: containerIndex, replaced: containerDeviceIDs(replaced), at: time.Now()}
}

// effectivePodDeviceUsage mirrors the accounting shape stored by PodManager.
// Non-sidecar init-container usage is part of the phase peak until the
// informer records its release, and excluded from steady-state usage after it.
func effectivePodDeviceUsage(pod *corev1.Pod, raw device.PodDevices, initReleased bool) device.PodDevices {
	if initReleased {
		return device.SteadyStateDeviceUsage(pod, raw)
	}
	return device.CollapseInitContainerUsage(pod, raw)
}

// replaceContainerDeviceEntry swaps one container's entry inside an encoded
// pod-device annotation value, preserving every other byte, so blanked
// entries and the separator layout survive the round trip unchanged.
func replaceContainerDeviceEntry(annotation string, index int, devices device.ContainerDevices) (string, error) {
	parts := strings.Split(annotation, device.OnePodMultiContainerSplitSymbol)
	if index < 0 || index >= len(parts) || parts[index] == "" {
		return "", fmt.Errorf("annotation has no container entry at index %d", index)
	}
	parts[index] = device.EncodeContainerDevices(devices)
	return strings.Join(parts, device.OnePodMultiContainerSplitSymbol), nil
}

// containerNameAt returns the pod's container name at the PodDevices
// position, counting init containers first.
func containerNameAt(pod *corev1.Pod, index int) (string, bool) {
	if index < 0 {
		return "", false
	}
	if index < len(pod.Spec.InitContainers) {
		return pod.Spec.InitContainers[index].Name, true
	}
	index -= len(pod.Spec.InitContainers)
	if index < len(pod.Spec.Containers) {
		return pod.Spec.Containers[index].Name, true
	}
	return "", false
}

// aggregateDeviceUsage returns one usage total per physical device.
func aggregateDeviceUsage(single device.PodSingleDevice) map[string]device.ContainerDevice {
	usage := make(map[string]device.ContainerDevice)
	for _, containerDevices := range single {
		for _, d := range containerDevices {
			total := usage[d.UUID]
			total.UUID = d.UUID
			total.Type = d.Type
			total.Usedmem += d.Usedmem
			total.Usedcores += d.Usedcores
			total.Slots += max(d.Slots, 1)
			usage[d.UUID] = total
		}
	}
	return usage
}

// effectiveUsageOnCandidate evaluates only one physical device. Init/app
// collapsing is independent per UUID, so filtering the raw rows first avoids
// copying and collapsing the pod's complete allocation for every candidate.
func effectiveUsageOnCandidate(pod *corev1.Pod, withoutMoved device.PodSingleDevice, deviceType string, containerIndex int, movedMemory, movedCores int64, candidateID string, initReleased bool) device.ContainerDevice {
	candidateRows := make(device.PodSingleDevice, len(withoutMoved))
	for index, containerDevices := range withoutMoved {
		for _, d := range containerDevices {
			if d.UUID == candidateID {
				candidateRows[index] = append(candidateRows[index], d)
			}
		}
	}
	// Annotation rows are raw container/device allocations and do not encode
	// collapsed Slots. This row therefore represents exactly the one slot that
	// NVIDIA Fit/AddResourceUsage will add after the preload is installed.
	candidateRows[containerIndex] = append(candidateRows[containerIndex], device.ContainerDevice{
		UUID:      candidateID,
		Type:      deviceType,
		Usedmem:   movedMemory,
		Usedcores: movedCores,
	})
	effective := effectivePodDeviceUsage(pod, device.PodDevices{deviceType: candidateRows}, initReleased)
	return aggregateDeviceUsage(effective[deviceType])[candidateID]
}

// preparePhaseAwareRefitUsage replaces this pod's cached contribution with a
// candidate-specific preload. The production refit currently accepts NVIDIA
// only; Nvidia.Fit adds one raw slot plus the requested memory and cores. The
// resulting per-device usage equals the pod's effective init/app usage on that
// candidate. Computing the full hypothetical through the shared collapse
// helpers also preserves native-sidecar ordering.
func preparePhaseAwareRefitUsage(node *NodeUsage, pod *corev1.Pod, cached, raw device.PodDevices, deviceType string, containerIndex int, movedMemory, movedCores int64, allowed map[string]struct{}, initReleased bool) {
	for _, containerDevices := range cached[deviceType] {
		releaseContainerUsage(node, deviceType, containerDevices)
	}

	withoutMoved := raw.DeepCopy()
	withoutMoved[deviceType][containerIndex] = nil
	withoutUsage := aggregateDeviceUsage(effectivePodDeviceUsage(pod, withoutMoved, initReleased)[deviceType])

	for _, deviceList := range node.Devices.DeviceLists {
		candidate := deviceList.Device
		if !deviceTypeMatches(candidate.Type, deviceType) {
			continue
		}
		preload, exists := withoutUsage[candidate.ID]
		_, candidateAllowed := allowed[candidate.ID]
		if candidateAllowed {
			withUsage := effectiveUsageOnCandidate(pod, withoutMoved[deviceType], deviceType, containerIndex, movedMemory, movedCores, candidate.ID, initReleased)
			preload = device.ContainerDevice{
				UUID:      candidate.ID,
				Type:      deviceType,
				Usedmem:   max(withUsage.Usedmem-movedMemory, 0),
				Usedcores: max(withUsage.Usedcores-movedCores, 0),
				Slots:     max(withUsage.Slots-1, 0),
			}
			exists = preload.Usedmem > 0 || preload.Usedcores > 0 || preload.Slots > 0
		}
		if !exists {
			continue
		}
		candidate.Used += preload.Slots
		candidate.Usedmem += preload.Usedmem
		candidate.Usedcores += preload.Usedcores
	}
}

// releaseContainerUsage subtracts reserved usage from the node usage snapshot
// in place. Raw entries have Slots=0 and count as one; collapsed entries may
// represent several concurrent containers.
func releaseContainerUsage(node *NodeUsage, deviceType string, reserved device.ContainerDevices) {
	for _, r := range reserved {
		for _, deviceList := range node.Devices.DeviceLists {
			if !matchesDevice(deviceList.Device, deviceType, r.UUID) {
				continue
			}
			deviceList.Device.Used = max(deviceList.Device.Used-max(r.Slots, 1), 0)
			deviceList.Device.Usedmem = max(deviceList.Device.Usedmem-r.Usedmem, 0)
			deviceList.Device.Usedcores = max(deviceList.Device.Usedcores-r.Usedcores, 0)
			break
		}
	}
}

// containerDeviceIDs extracts the UUIDs from a list of container devices.
func containerDeviceIDs(devices device.ContainerDevices) []string {
	ids := make([]string, 0, len(devices))
	for _, d := range devices {
		ids = append(ids, d.UUID)
	}
	return ids
}

// numaRefitFailure logs and wraps a refit refusal for the wire.
func numaRefitFailure(pod *corev1.Pod, format string, args ...any) device.NumaRefitResponse {
	reason := fmt.Sprintf(format, args...)
	if pod != nil {
		klog.InfoS("NUMA refit refused", "pod", klog.KObj(pod), "reason", reason)
	} else {
		klog.InfoS("NUMA refit refused", "reason", reason)
	}
	return device.NumaRefitResponse{Succeeded: false, FailureReason: reason}
}

// numaRefitFailureEvent additionally records a warning event on the pod.
func (s *Scheduler) numaRefitFailureEvent(pod *corev1.Pod, format string, args ...any) device.NumaRefitResponse {
	response := numaRefitFailure(pod, format, args...)
	s.recordNumaRefitResultEvent(pod, "", fmt.Errorf("%s", response.FailureReason))
	return response
}
