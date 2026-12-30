/*
 * Copyright (c) 2024, HAMi.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/cdi"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/info"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"
)

// GetLibPath returns the path to the vGPU library.
func GetLibPath() string {
	libPath := hostHookPath + "/vgpu/libvgpu.so." + info.GetVersion()
	if _, err := os.Stat(libPath); os.IsNotExist(err) {
		libPath = hostHookPath + "/vgpu/libvgpu.so"
	}
	return libPath
}

// decodePodSingleDevice decodes the pod's device allocation annotation for the
// given device type into a PodSingleDevice slice. Each element corresponds to
// one container (init containers first, then regular containers).
func decodePodSingleDevice(dtype string, p *corev1.Pod) (device.PodSingleDevice, error) {
	pdevices, err := device.DecodePodDevices(device.InRequestDevices, p.Annotations)
	if err != nil {
		return nil, err
	}
	pd, ok := pdevices[dtype]
	if !ok {
		return nil, errors.New("device request not found")
	}
	return pd, nil
}

// popNextContainerDevices finds and erases the first non-empty ContainerDevices
// from podSingleDev in place, returning the corresponding pod container and the
// popped devices. The container resolution uses the same init-then-regular
// ordering convention as the annotation encoder. It does NOT touch the API
// server, the caller is responsible for patching the annotation once after the
// loop completes.
func popNextContainerDevices(pod *corev1.Pod, podSingleDev device.PodSingleDevice) (corev1.Container, device.ContainerDevices, error) {
	initContainerCount := len(pod.Spec.InitContainers)
	for i, ctrDevs := range podSingleDev {
		if len(ctrDevs) > 0 {
			podSingleDev[i] = device.ContainerDevices{}
			if i < initContainerCount {
				return pod.Spec.InitContainers[i], ctrDevs, nil
			}
			regularIdx := i - initContainerCount
			if regularIdx >= len(pod.Spec.Containers) {
				return corev1.Container{}, nil, fmt.Errorf("container index %d out of range (init=%d, regular=%d)", i, initContainerCount, len(pod.Spec.Containers))
			}
			return pod.Spec.Containers[regularIdx], ctrDevs, nil
		}
	}
	return corev1.Container{}, nil, errors.New("no pending device allocation found")
}

// validateContainerAllocation rejects an allocation handing the container more
// than its own resource limits ask for (issue #3041). A MIG slice is charged
// its profile's capacity rather than the raw request, so it is checked by
// validateMigAllocation instead.
func (plugin *NvidiaDevicePlugin) validateContainerAllocation(ctr *corev1.Container, allocated device.ContainerDevices) error {
	if plugin.operatingMode == "mig" {
		return nil
	}
	dev, ok := device.GetDevices()[nvidia.NvidiaGPUDevice]
	if !ok {
		return nil
	}
	req, err := dev.GenerateResourceRequests(ctr)
	if err != nil {
		return err
	}
	return device.ValidateContainerAllocation(ctr.Name, req, allocated, plugin.registeredMemoryMB, device.CoresInRequestUnits)
}

// registeredMigCard is a MIG card as registered: the memory the scheduler sized
// percentage requests against, and the profiles it can offer.
type registeredMigCard struct {
	memoryMB int64
	profiles []device.MigProfile
}

// rememberMigCard records what was registered for a MIG card.
func (plugin *NvidiaDevicePlugin) rememberMigCard(uuid string, memoryMB int64, profiles []device.MigProfile) {
	plugin.registeredMigMu.Lock()
	defer plugin.registeredMigMu.Unlock()
	if plugin.registeredMig == nil {
		plugin.registeredMig = map[string]registeredMigCard{}
	}
	plugin.registeredMig[uuid] = registeredMigCard{memoryMB: memoryMB, profiles: append([]device.MigProfile(nil), profiles...)}
}

// registeredMigProfile looks up a profile among those registered for a card.
// known is false when nothing was registered for the card yet. A name that is
// not registered falls back to a registered profile with the same slice count,
// such as 1g.12gb to 1g.18gb, because the slice count alone picks the NVML
// profile and the memory comes from NVML. That keeps a slice reserved under an
// older allowlist that named the profile differently.
func (plugin *NvidiaDevicePlugin) registeredMigProfile(uuid, name string) (profile device.MigProfile, found, known bool) {
	plugin.registeredMigMu.RLock()
	defer plugin.registeredMigMu.RUnlock()
	card, known := plugin.registeredMig[uuid]
	for _, p := range card.profiles {
		if p.Name == name {
			return p, true, true
		}
	}
	for _, p := range card.profiles {
		if profileSliceKey(p.Name) == profileSliceKey(name) {
			return p, true, true
		}
	}
	return device.MigProfile{}, false, known
}

// registeredMigMemoryMB returns the memory registered for a MIG card. Memory
// scaling does not apply in MIG mode, so this is not registeredMemoryMB.
func (plugin *NvidiaDevicePlugin) registeredMigMemoryMB(uuid string) (int64, bool) {
	plugin.registeredMigMu.RLock()
	defer plugin.registeredMigMu.RUnlock()
	card, ok := plugin.registeredMig[uuid]
	return card.memoryMB, ok
}

// requestedMigMemoryMB returns the memory a request needs from a slice of the
// card, sized the way the scheduler sizes it.
func (plugin *NvidiaDevicePlugin) requestedMigMemoryMB(req device.ContainerDeviceRequest, uuid string) (int64, bool) {
	limit, bounded := device.RequestedMemoryMB(req, uuid, plugin.registeredMigMemoryMB)
	if !bounded || req.Memreq > 0 {
		return limit, bounded
	}
	plugin.registeredMigMu.RLock()
	defer plugin.registeredMigMu.RUnlock()
	card := plugin.registeredMig[uuid]
	return nvidia.MigMemoryForPercentage(card.profiles, card.memoryMB, req.MemPercentagereq), true
}

// validateMigAllocation rejects a MIG slice the node would not have offered
// (issue #3077). The slice is charged its profile's capacity, so it cannot be
// compared with the request directly. Two inputs a pod cannot change stand in
// for that: the profiles this plugin registered, which come from the node's
// allowlist, and the container's own memory request. The profile must be
// registered and large enough for the request. A card with no registered
// profiles yet, as right after a restart, is left to the scheduler's choice.
func (plugin *NvidiaDevicePlugin) validateMigAllocation(pod *corev1.Pod, ctr *corev1.Container) error {
	allocations, err := nvidia.DecodeMigAllocations(pod.Annotations[nvidia.MigAllocationsAnnotation])
	if err != nil {
		return err
	}
	index := containerIndex(pod, ctr.Name)
	var req device.ContainerDeviceRequest
	if dev, ok := device.GetDevices()[nvidia.NvidiaGPUDevice]; ok {
		if req, err = dev.GenerateResourceRequests(ctr); err != nil {
			return err
		}
	}
	for _, allocation := range allocations {
		if allocation.ContainerIndex != index {
			continue
		}
		profile, found, known := plugin.registeredMigProfile(allocation.GPUUUID, allocation.Profile)
		if !known {
			klog.InfoS("No MIG profiles registered for card yet, skipping the profile check",
				"container", ctr.Name, "gpu", allocation.GPUUUID, "profile", allocation.Profile)
			continue
		}
		if !found {
			return fmt.Errorf("container %s is allocated MIG profile %s on device %s, which this node does not offer",
				ctr.Name, allocation.Profile, allocation.GPUUUID)
		}
		if limit, bounded := plugin.requestedMigMemoryMB(req, allocation.GPUUUID); bounded && profile.MemoryMB < limit {
			return fmt.Errorf("container %s is allocated MIG profile %s with %d MB on device %s but requests %d MB",
				ctr.Name, allocation.Profile, profile.MemoryMB, allocation.GPUUUID, limit)
		}
	}
	return nil
}

// containerIndex numbers a container the way the allocation annotations do:
// init containers first, then the regular ones. It returns -1 for a name the
// pod does not have.
func containerIndex(pod *corev1.Pod, name string) int {
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == name {
			return i
		}
	}
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == name {
			return len(pod.Spec.InitContainers) + i
		}
	}
	return -1
}

// registeredMemoryMB returns the memory this plugin published for a card, which
// is what the scheduler sized a percentage request against, oversubscription
// included. A card whose memory NVML cannot report, such as GB10, registered
// preConfiguredDeviceMemory instead, so that is the total here too.
func (plugin *NvidiaDevicePlugin) registeredMemoryMB(uuid string) (int64, bool) {
	if plugin.rm == nil {
		return 0, false
	}
	card, ok := plugin.rm.Devices()[uuid]
	if !ok || card == nil {
		return 0, false
	}
	total := int64(card.TotalMemory / 1024 / 1024)
	if card.TotalMemory == 0 && plugin.schedulerConfig.PreConfiguredDeviceMemory != nil && *plugin.schedulerConfig.PreConfiguredDeviceMemory > 0 {
		total = *plugin.schedulerConfig.PreConfiguredDeviceMemory
	}
	if plugin.schedulerConfig.DeviceMemoryScaling != nil && *plugin.schedulerConfig.DeviceMemoryScaling != 1 {
		total = int64(float64(total) * *plugin.schedulerConfig.DeviceMemoryScaling)
	}
	return total, true
}

// patchErasedAnnotation patches the pod's device annotation with the given
// podSingleDev (which has had some containers popped). It also updates
// pod.Annotations in place so that subsequent Allocate calls within the same
// kubelet invocation see the erased state.
func patchErasedAnnotation(pod *corev1.Pod, dtype string, podSingleDev device.PodSingleDevice) error {
	klog.V(5).Infof("After erase annotation, remaining devices: %v", podSingleDev)
	encoded := device.EncodePodSingleDevice(podSingleDev)
	annoKey := device.InRequestDevices[dtype]
	newAnnos := map[string]string{annoKey: encoded}
	if err := util.PatchPodAnnotations(pod, newAnnos); err != nil {
		return err
	}
	pod.Annotations[annoKey] = encoded
	return nil
}

func (nv *NvidiaDevicePlugin) DisableOtherNVMLOperation() {
	// Create MIG apply lock file
	if err := CreateMigApplyLock(); err != nil {
		// If the lock file creation fails, it is highly likely that the mig apply will be failed, so the plugin should terminate.
		klog.Fatalf("Failed to create MIG apply lock: %v", err)
		return
	}

	nv.disableHealthChecks <- true
	nv.disableWatchAndRegister <- true
	//wait for disableHealthChecks to be closed,signal must be true or wait forever
	var ackHealthCheck bool
	var ackWatchAndRegister bool
	for {
		select {
		case ackDisableHealthChecksSignal := <-nv.ackDisableHealthChecks:
			if ackDisableHealthChecksSignal {
				ackHealthCheck = true
			} else {
				continue
			}
		case ackWatchAndRegisterSignal := <-nv.ackDisableWatchAndRegister:
			if ackWatchAndRegisterSignal {
				ackWatchAndRegister = true
			} else {
				continue
			}
		}
		if ackHealthCheck && ackWatchAndRegister {
			break
		}
	}
}

func (nv *NvidiaDevicePlugin) EnableOtherNVMLOperation() {
	// Remove MIG apply lock file
	if err := RemoveMigApplyLock(); err != nil {
		klog.Errorf("Failed to remove MIG apply lock: %v", err)
	}

	nv.disableHealthChecks <- false
	nv.disableWatchAndRegister <- false
}

// Helper function to check if a model is in the list of models.
func containsModel(target string, models []string) bool {
	for _, model := range models {
		if strings.Contains(target, model) {
			return true
		}
	}
	return false
}

// GetContainerDeviceStrArray resolves container devices. In MIG mode the caller
// must hold applyMutex across this call and the runtime annotation update.
func (nv *NvidiaDevicePlugin) GetContainerDeviceStrArray(c device.ContainerDevices, pod *corev1.Pod, containerName string) ([]string, error) {
	if nv.operatingMode != "mig" {
		out := make([]string, 0, len(c))
		for _, value := range c {
			out = append(out, value.UUID)
		}
		return out, nil
	}
	if nv.migMgr == nil || pod == nil {
		return nil, fmt.Errorf("MIG allocation requires an initialized manager and Pod")
	}
	containerIndex := -1
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == containerName {
			containerIndex = i
			break
		}
	}
	if containerIndex < 0 {
		for i := range pod.Spec.Containers {
			if pod.Spec.Containers[i].Name == containerName {
				containerIndex = len(pod.Spec.InitContainers) + i
				break
			}
		}
	}
	if containerIndex < 0 {
		return nil, fmt.Errorf("container %q not found in Pod", containerName)
	}
	allocations, err := nvidia.DecodeMigAllocations(pod.Annotations[nvidia.MigAllocationsAnnotation])
	if err != nil {
		return nil, fmt.Errorf("decode scheduler MIG allocations: %w", err)
	}
	containerAllocations := make([]nvidia.MigAllocation, 0, len(c))
	for _, allocation := range allocations {
		if allocation.ContainerIndex == containerIndex {
			containerAllocations = append(containerAllocations, allocation)
		}
	}
	sort.Slice(containerAllocations, func(i, j int) bool { return containerAllocations[i].DeviceIndex < containerAllocations[j].DeviceIndex })
	if len(containerAllocations) != len(c) {
		return nil, fmt.Errorf("container %s has %d MIG reservations, requested %d devices", containerName, len(containerAllocations), len(c))
	}
	createdMigUUIDs := make([]string, 0, len(c))
	reusedMigUUIDs := make([]string, 0, len(c))
	allocationCompleted := false
	defer func() {
		if allocationCompleted {
			return
		}
		for i := len(createdMigUUIDs) - 1; i >= 0; i-- {
			if err := nv.migMgr.Release(createdMigUUIDs[i]); err != nil {
				klog.ErrorS(err, "failed to roll back partial MIG allocation", "uuid", createdMigUUIDs[i])
			} else {
				nv.removeReclaimedMIGArtifacts([]string{createdMigUUIDs[i]})
			}
		}
		for _, uuid := range reusedMigUUIDs {
			nv.migMgr.MarkIdle(uuid)
		}
	}()
	out := make([]string, 0, len(c))
	for i, reservation := range containerAllocations {
		if reservation.GPUUUID != c[i].UUID {
			return nil, fmt.Errorf("MIG reservation GPU %s does not match allocated GPU %s", reservation.GPUUUID, c[i].UUID)
		}
		gpuIndex, ok := nv.migMgr.gpuUUIDToIndex(reservation.GPUUUID)
		if !ok {
			return nil, fmt.Errorf("resolve parent GPU %s", reservation.GPUUUID)
		}
		placement := nvml.GpuInstancePlacement{Start: reservation.Placement.Start, Size: reservation.Placement.Size}
		result, err := nv.migMgr.EnsureAllocation(gpuIndex, reservation.Profile, placement)
		nv.removeReclaimedMIGArtifacts(result.Reclaimed)
		if err != nil {
			return nil, err
		}
		migUUID := result.MigUUID
		if result.Created {
			createdMigUUIDs = append(createdMigUUIDs, migUUID)
		} else if result.Reused {
			reusedMigUUIDs = append(reusedMigUUIDs, migUUID)
		}
		if err := nv.persistMIGOwnership(allocationKey(gpuIndex, reservation.Profile, placement)); err != nil {
			return nil, err
		}
		if nv.deviceListStrategies.AnyCDIEnabled() {
			handler, ok := nv.cdiHandler.(cdi.DynamicMIGInterface)
			if !ok {
				return nil, fmt.Errorf("dynamic MIG CDI handler is unavailable")
			}
			record, err := nv.dynamicMIGRecord(gpuIndex, reservation.GPUUUID, reservation.Profile, placement)
			if err != nil {
				return nil, err
			}
			if _, err := handler.EnsureDynamicMIGDevice(record); err != nil {
				return nil, fmt.Errorf("publish CDI entry for MIG device %s: %w", migUUID, err)
			}
		}
		out = append(out, migUUID)
	}
	allocationCompleted = true
	return out, nil
}

func (nv *NvidiaDevicePlugin) removeReclaimedMIGArtifacts(uuids []string) {
	if len(uuids) == 0 {
		return
	}
	nv.removeMIGOwnership(uuids)
	if !nv.deviceListStrategies.AnyCDIEnabled() {
		return
	}
	if nv.pendingCDIRemovals == nil {
		nv.pendingCDIRemovals = make(map[string]struct{})
	}
	for _, uuid := range uuids {
		nv.pendingCDIRemovals[uuid] = struct{}{}
	}
	handler, ok := nv.cdiHandler.(cdi.DynamicMIGInterface)
	if !ok {
		klog.ErrorS(nil, "dynamic MIG CDI handler is unavailable during reclamation")
		return
	}
	for _, uuid := range uuids {
		if err := handler.RemoveDynamicMIGDevice(uuid); err != nil {
			klog.ErrorS(err, "failed to remove reclaimed MIG CDI entry", "uuid", uuid)
			nv.pendingCDIRemovals[uuid] = struct{}{}
			continue
		}
		delete(nv.pendingCDIRemovals, uuid)
	}
}

func (nv *NvidiaDevicePlugin) dynamicMIGRecord(gpuIndex int, parentUUID, profile string, placement nvml.GpuInstancePlacement) (cdi.DynamicMIGDevice, error) {
	info, ok := nv.migMgr.AllocationRuntimeInfo(gpuIndex, profile, placement)
	if !ok {
		return cdi.DynamicMIGDevice{}, fmt.Errorf("MIG runtime information is missing for GPU %s", parentUUID)
	}
	gpu, ret := nv.migMgr.nvmllib.DeviceGetHandleByIndex(gpuIndex)
	if ret != nvml.SUCCESS {
		return cdi.DynamicMIGDevice{}, fmt.Errorf("get parent GPU %d: %s", gpuIndex, nvml.ErrorString(ret))
	}
	minor, ret := gpu.GetMinorNumber()
	if ret != nvml.SUCCESS {
		return cdi.DynamicMIGDevice{}, fmt.Errorf("get parent GPU minor: %s", nvml.ErrorString(ret))
	}
	return cdi.DynamicMIGDevice{
		MIGUUID: info.MigUUID, ParentGPUUUID: parentUUID, ParentMinor: minor,
		GPUInstanceID: info.GIID, ComputeInstanceID: info.CIID,
	}, nil
}

var podAllocationTrySuccess = func(nodeName string, devName string, lockName string, pod *corev1.Pod) {
	// Nothing calls this again for the pod, so one failed read must not leave the node locked.
	var refreshed *corev1.Pod
	err := retry.OnError(nodelock.DefaultStrategy, func(err error) bool {
		return !apierrors.IsNotFound(err)
	}, func() (err error) {
		refreshed, err = client.GetClient().CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		return err
	})
	if err != nil {
		klog.Errorf("Error getting pod %s/%s: %v", pod.Namespace, pod.Name, err)
		return
	}
	annos := refreshed.Annotations[device.InRequestDevices[devName]]
	klog.Infof("Trying allocation success: %s", annos)
	for _, val := range device.DevicesToHandle {
		if strings.Contains(annos, val) {
			return
		}
	}
	klog.Infof("All devices allocate success, releasing lock")
	PodAllocationSuccess(nodeName, pod, lockName)
}

func PodAllocationTrySuccess(nodeName string, devName string, lockName string, pod *corev1.Pod) {
	podAllocationTrySuccess(nodeName, devName, lockName, pod)
}

func PodAllocationSuccess(nodeName string, pod *corev1.Pod, lockName string) {
	klog.Infof("Pod allocation successful for pod %s/%s on node %s", pod.Namespace, pod.Name, nodeName)
	updatePodAnnotationsAndReleaseLock(nodeName, pod, lockName, util.DeviceBindSuccess)
}

// updatePodAnnotationsAndReleaseLock updates the device binding phase annotation on the pod
// and releases the node lock associated with the allocation.
func updatePodAnnotationsAndReleaseLock(nodeName string, pod *corev1.Pod, lockName string, deviceBindPhase string) {
	if pod == nil || nodeName == "" {
		return
	}
	newAnnos := map[string]string{util.DeviceBindPhase: deviceBindPhase}
	if err := util.PatchPodAnnotations(pod, newAnnos); err != nil {
		klog.Errorf("Failed to patch pod annotations for pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	if err := nodelock.ReleaseNodeLock(nodeName, lockName, pod, false); err != nil {
		klog.Errorf("Failed to release node lock for node %s and lock %s: %v", nodeName, lockName, err)
	}
}

// podAllocationFailed logs allocation failure and delegates to updatePodAnnotationsAndReleaseLock
// with DeviceBindFailed to update pod annotations and release the node lock.
var podAllocationFailed = func(nodeName string, pod *corev1.Pod, lockName string) {
	if pod != nil {
		klog.Infof("Pod allocation failed for pod %s/%s on node %s", pod.Namespace, pod.Name, nodeName)
	}
	updatePodAnnotationsAndReleaseLock(nodeName, pod, lockName, util.DeviceBindFailed)
}

// PodAllocationFailed marks a pod allocation attempt as failed by setting the device bind phase
// to DeviceBindFailed and releasing the node lock on the specified node.
func PodAllocationFailed(nodeName string, pod *corev1.Pod, lockName string) {
	podAllocationFailed(nodeName, pod, lockName)
}
