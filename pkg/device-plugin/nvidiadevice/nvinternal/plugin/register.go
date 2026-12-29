/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */

/*
 * Licensed to NVIDIA CORPORATION under one or more contributor
 * license agreements. See the NOTICE file distributed with
 * this work for additional information regarding copyright
 * ownership. NVIDIA CORPORATION licenses this file to you under
 * the Apache License, Version 2.0 (the "License"); you may
 * not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

/*
 * Modifications Copyright The HAMi Authors. See
 * GitHub history for details.
 */

package plugin

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// int8Slice wraps an []int8 with more functions.
type int8Slice []int8

// String turns a nil terminated int8Slice into a string
func (s int8Slice) String() string {
	var b []byte
	for _, c := range s {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	return string(b)
}

// GetNumaNode returns the NUMA node associated with the GPU device
func GetNumaNode(d nvml.Device) (bool, int, error) {
	info, ret := d.GetPciInfo()
	if ret != nvml.SUCCESS {
		return false, 0, fmt.Errorf("error getting PCI Bus Info of device: %v", ret)
	}
	// Discard leading zeros.
	busID := strings.ToLower(strings.TrimPrefix(int8Slice(info.BusId[:]).String(), "0000"))
	b, err := os.ReadFile(fmt.Sprintf("/sys/bus/pci/devices/%s/numa_node", busID))
	if err != nil {
		return false, 0, err
	}
	node, err := strconv.Atoi(string(bytes.TrimSpace(b)))
	if err != nil {
		return false, 0, fmt.Errorf("error parsing value for NUMA node: %v", err)
	}
	if node < 0 {
		return false, 0, nil
	}
	return true, node, nil
}

// nvmlInit is overridable in tests to simulate NVML init failures without a real driver.
var nvmlInit = nvml.Init

// calculateGPUScore is overridable in tests to simulate topology-score calculation failures.
var calculateGPUScore = nvidia.CalculateGPUScore

func (plugin *NvidiaDevicePlugin) getAPIDevices() (*[]*device.DeviceInfo, error) {
	devs := plugin.Devices()
	klog.V(5).InfoS("getAPIDevices", "devices", devs)
	getHandle := nvml.DeviceGetHandleByUUID
	// Remote Start leaves the MIG manager inactive; registration uses its own NVML session.
	if plugin.migMgr != nil && plugin.operatingMode != nvidia.RemoteMode {
		done, err := plugin.migMgr.beginOperation()
		if err != nil {
			return nil, fmt.Errorf("query GPU inventory (operating mode %q): %w", plugin.operatingMode, err)
		}
		defer done()
		getHandle = plugin.migMgr.nvmllib.DeviceGetHandleByUUID
	} else if plugin.operatingMode == nvidia.MigMode {
		return nil, fmt.Errorf("MIG manager is not configured")
	} else {
		if ret := nvmlInit(); ret != nvml.SUCCESS {
			return nil, fmt.Errorf("nvml init failed: %v", ret)
		}
		defer nvml.Shutdown()
	}
	res := make([]*device.DeviceInfo, 0, len(devs))

	// Log mode-related warnings once per scan instead of per device
	isMigMode := plugin.operatingMode == nvidia.MigMode
	if isMigMode {
		klog.V(3).Info("MIG mode enabled: memory scaling and core scaling are not applied")
	}

	// Only withdraw a card on a known unusable status. Retry an inconclusive
	// scan before publishing any part of it, including node capacity.
	for UUID, dev := range devs {
		ndev, ret := getHandle(UUID)
		if ret != nvml.SUCCESS {
			if !nvidia.IsUnusableGPU(ret) {
				return nil, fmt.Errorf("get device handle for %s: %v", UUID, ret)
			}
			klog.Errorf("skipping device uuid=%s: nvml DeviceGetHandleByUUID failed: %v", UUID, ret)
			continue
		}
		idx, ret := ndev.GetIndex()
		if ret != nvml.SUCCESS {
			if !nvidia.IsUnusableGPU(ret) {
				return nil, fmt.Errorf("get device index for %s: %v", UUID, ret)
			}
			klog.Errorf("skipping device uuid=%s: nvml GetIndex failed: %v", UUID, ret)
			continue
		}
		memoryTotal := 0
		memory, ret := ndev.GetMemoryInfo()
		switch ret {
		case nvml.SUCCESS:
			memoryTotal = int(memory.Total)
		case nvml.ERROR_NOT_SUPPORTED:
			// Unified memory architecture GPUs (e.g., NVIDIA GB10/DGX Spark) don't support
			// traditional memory queries. Use PreConfiguredDeviceMemory from config as fallback.
			if plugin.schedulerConfig.PreConfiguredDeviceMemory != nil && *plugin.schedulerConfig.PreConfiguredDeviceMemory > 0 {
				memoryTotal = int(*plugin.schedulerConfig.PreConfiguredDeviceMemory) * 1024 * 1024
				klog.Warningf("GetMemoryInfo not supported for device %s, using configured PreConfiguredDeviceMemory: %d MB",
					UUID, *plugin.schedulerConfig.PreConfiguredDeviceMemory)
			} else {
				klog.Errorf("GetMemoryInfo not supported for device %s (unified memory architecture) "+
					"and PreConfiguredDeviceMemory not configured. Skipping this device. "+
					"Set 'preConfiguredDeviceMemory' in nvidia config to the total GPU memory in MB.", UUID)
				continue
			}
		default:
			if !nvidia.IsUnusableGPU(ret) {
				return nil, fmt.Errorf("get device memory for %s: %v", UUID, ret)
			}
			klog.Errorf("skipping device uuid=%s: nvml GetMemoryInfo failed: %v", UUID, ret)
			continue
		}
		Model, ret := ndev.GetName()
		if ret != nvml.SUCCESS {
			if !nvidia.IsUnusableGPU(ret) {
				return nil, fmt.Errorf("get device name for %s: %v", UUID, ret)
			}
			klog.Errorf("skipping device uuid=%s: nvml GetName failed: %v", UUID, ret)
			continue
		}
		// The topology score skips such a GPU, so registration must skip it too.
		if _, _, ret := ndev.GetMigMode(); nvidia.IsUnusableGPU(ret) {
			klog.Errorf("skipping device uuid=%s: nvml GetMigMode failed: %v", UUID, ret)
			continue
		} else if ret != nvml.SUCCESS && ret != nvml.ERROR_NOT_SUPPORTED {
			return nil, fmt.Errorf("get MIG mode for %s: %v", UUID, ret)
		}

		registeredmem := int64(memoryTotal / 1024 / 1024)
		if plugin.schedulerConfig.DeviceMemoryScaling != nil && *plugin.schedulerConfig.DeviceMemoryScaling != 1 && !isMigMode {
			registeredmem = int64(float64(registeredmem) * *plugin.schedulerConfig.DeviceMemoryScaling)
			klog.V(3).Infof("Device id=%v: MemoryScaling=%v, registeredmem=%v", idx, *plugin.schedulerConfig.DeviceMemoryScaling, registeredmem)
		}
		// when NVIDIA-Tesla P4, the device info is : ID:GPU-e290caca-2f0c-9582-acab-67a142b61ffa,Health:Healthy,Topology:nil,
		// it is more reasonable to think of healthy as case-insensitive
		health := strings.EqualFold(dev.Health, "healthy") && !plugin.remoteUnhealthy[UUID]
		ok, numa, err := GetNumaNode(ndev)
		if !ok {
			klog.ErrorS(err, "failed to get numa information from sysfs", "idx", idx)
		}
		Model = nvidia.NormalizeDeviceModel(Model)
		devcore := int64(100)
		if !isMigMode && plugin.schedulerConfig.DeviceCoreScaling != nil {
			devcore = int64(*plugin.schedulerConfig.DeviceCoreScaling * 100)
		}
		deviceSplitCount := uint(10)
		if plugin.schedulerConfig.DeviceSplitCount != nil {
			deviceSplitCount = *plugin.schedulerConfig.DeviceSplitCount
		}

		// The device may have failed since the inventory was copied above.
		if _, failed := plugin.unhealthy.Load(UUID); failed {
			health = false
		}
		info := &device.DeviceInfo{
			ID:      UUID,
			Index:   uint(idx),
			Count:   int64(deviceSplitCount),
			Devmem:  registeredmem,
			Devcore: devcore,
			Type:    Model,
			Numa:    numa,
			Mode:    plugin.operatingMode,
			Health:  health,
		}
		if plugin.mpsV3 != nil {
			info.Health = info.Health && plugin.mpsV3.gpuHealthy(UUID)
			info.CustomInfo = plugin.mpsV3.deviceInfo(UUID)
		}
		if plugin.operatingMode == nvidia.CgroupMode && plugin.cgroupCompute != "" {
			if info.CustomInfo == nil {
				info.CustomInfo = map[string]any{}
			}
			info.CustomInfo[nvidia.CgroupComputeModeKey] = plugin.cgroupCompute
		}
		if isMigMode {
			info.MIGProfiles = plugin.discoverMigProfiles(ndev, Model)
			if len(info.MIGProfiles) == 0 {
				klog.InfoS("skip MIG device with no discovered profile capacity", "id", UUID, "model", Model)
				continue
			}
			unmanaged, err := plugin.migMgr.unmanagedPlacements(idx, ndev)
			if isUnusableGPUError(err) {
				klog.Errorf("skipping device uuid=%s: %v", UUID, err)
				continue
			} else if err != nil {
				return nil, err
			}
			withdrawMigPlacements(info.MIGProfiles, unmanaged)
			info.Count = 0
			for _, profile := range info.MIGProfiles {
				if int64(profile.InstanceCount) > info.Count {
					info.Count = int64(profile.InstanceCount)
				}
			}
		}
		res = append(res, info)
		klog.V(3).Infof("Registered device id=%v, memory=%vMB, type=%v, numa=%v, health=%v", idx, registeredmem, Model, numa, health)
	}
	// Only a complete scan replaces the profiles Allocate checks against.
	if isMigMode {
		for _, info := range res {
			plugin.rememberMigCard(info.ID, info.Devmem, info.MIGProfiles)
		}
	}
	// devs is a map, so sort the result. RegisterInAnnotation compares the
	// encoded list with deviceCache to decide whether to patch the node.
	slices.SortFunc(res, func(a, b *device.DeviceInfo) int {
		return cmp.Or(cmp.Compare(a.Index, b.Index), strings.Compare(a.ID, b.ID))
	})
	return &res, nil
}

// withdrawMigPlacements removes the placements that overlap an occupied one.
// A profile without placements stays registered, because the containers that
// already use it are checked against the registered profiles.
func withdrawMigPlacements(profiles []device.MigProfile, occupied []nvml.GpuInstancePlacement) {
	for i := range profiles {
		profiles[i].Placements = slices.DeleteFunc(profiles[i].Placements, func(p device.MigPlacement) bool {
			return slices.ContainsFunc(occupied, func(o nvml.GpuInstancePlacement) bool {
				return placementsOverlap(nvml.GpuInstancePlacement{Start: p.Start, Size: p.Size}, o)
			})
		})
	}
}

func (plugin *NvidiaDevicePlugin) discoverMigProfiles(dev nvml.Device, model string) []device.MigProfile {
	out := make([]device.MigProfile, 0)
	var lib nvml.Interface
	if plugin.migMgr != nil {
		lib = plugin.migMgr.nvmllib
	}
	var fullGPUMultiprocessors uint32
	for _, profileID := range profileNameToGIProfileID {
		profileInfo, ret := dev.GetGpuInstanceProfileInfo(profileID)
		if ret == nvml.SUCCESS && profileInfo.MultiprocessorCount > fullGPUMultiprocessors {
			fullGPUMultiprocessors = profileInfo.MultiprocessorCount
		}
	}
	for _, allowed := range plugin.schedulerConfig.MigProfileAllowlist {
		if !containsModel(model, allowed.Models) {
			continue
		}
		klog.InfoS("discovering MIG profile capabilities", "model", model, "profiles", allowed.Profiles)
		// Two allowlist names with one slice key select one NVML profile. It is
		// registered once under the NVML name, or under each allowlist name
		// when the NVML name cannot be used.
		type discoveredProfile struct {
			id   int
			name string
		}
		discovered := make(map[discoveredProfile]bool)
		for _, profileName := range allowed.Profiles {
			profileID, ok := profileNameToGIProfileID[profileSliceKey(profileName)]
			if !ok {
				continue
			}
			profileInfo, ret := dev.GetGpuInstanceProfileInfo(profileID)
			if ret != nvml.SUCCESS {
				klog.InfoS("skip MIG profile placement discovery", "profile", profileName, "step", "profile-info", "err", nvml.ErrorString(ret))
				continue
			}
			placements, ret := dev.GetGpuInstancePossiblePlacements(&profileInfo)
			if ret != nvml.SUCCESS {
				klog.InfoS("skip MIG profile placement discovery", "profile", profileName, "step", "possible-placements", "err", nvml.ErrorString(ret))
				continue
			}
			key := discoveredProfile{id: profileID, name: migProfileName(lib, dev, model, profileID, profileName)}
			if discovered[key] {
				continue
			}
			profile := device.MigProfile{
				Name: key.name, MemoryMB: int64(profileInfo.MemorySizeMB),
				SliceCount: profileInfo.SliceCount, InstanceCount: profileInfo.InstanceCount,
			}
			if fullGPUMultiprocessors > 0 {
				profile.Core = int64((profileInfo.MultiprocessorCount*100 + fullGPUMultiprocessors - 1) / fullGPUMultiprocessors)
			}
			for _, placement := range placements {
				profile.Placements = append(profile.Placements, device.MigPlacement{Start: placement.Start, Size: placement.Size})
			}
			discovered[key] = true
			out = append(out, profile)
		}
		break
	}
	klog.InfoS("discovered MIG profile capabilities", "model", model, "profiles", out)
	return out
}

// gpuInstanceProfileInfoV2 is a variable because the V2 handler calls the
// driver directly, so a mock device cannot answer it.
var gpuInstanceProfileInfoV2 = func(dev nvml.Device, profileID int) (nvml.GpuInstanceProfileInfo_v2, nvml.Return) {
	return dev.GetGpuInstanceProfileInfoV(profileID).V2()
}

// nvmlMigProfileName returns the name NVML gives a GPU instance profile, without the "MIG " prefix.
func nvmlMigProfileName(lib nvml.Interface, dev nvml.Device, profileID int) (string, bool) {
	// Calling a symbol the driver lacks crashes instead of returning an error.
	if lib == nil || lib.Extensions().LookupSymbol("nvmlDeviceGetGpuInstanceProfileInfoV") != nil {
		return "", false
	}
	info, ret := gpuInstanceProfileInfoV2(dev, profileID)
	if ret != nvml.SUCCESS {
		return "", false
	}
	name := strings.TrimPrefix(int8Slice(info.Name[:]).String(), "MIG ")
	return name, name != ""
}

// reportedMigProfileNames holds the model and allowlist name pairs already
// warned about, because registration repeats.
var reportedMigProfileNames sync.Map

// migProfileName prefers the profile name NVML reports and falls back to the allowlist name.
func migProfileName(lib nvml.Interface, dev nvml.Device, model string, profileID int, allowlistName string) string {
	name, ok := nvmlMigProfileName(lib, dev, profileID)
	if !ok || profileSliceKey(name) != profileSliceKey(allowlistName) {
		return allowlistName
	}
	if name != allowlistName {
		// Warn once per model and allowlist name.
		if _, reported := reportedMigProfileNames.LoadOrStore(model+"/"+allowlistName, struct{}{}); !reported {
			klog.Warningf("MIG profile %q in migProfileAllowlist is matched by slice count to the profile NVML calls %q on %s; the NVML name is registered", allowlistName, name, model)
		}
	}
	return name
}

func nodeCapacityMatches(node *corev1.Node, resources corev1.ResourceList) bool {
	for name, want := range resources {
		for _, reported := range []corev1.ResourceList{node.Status.Capacity, node.Status.Allocatable} {
			if got, ok := reported[name]; !ok || got.Cmp(want) != 0 {
				return false
			}
		}
	}
	return true
}

// RegisterInAnnotation scans devices and patches node annotations.
// Returns (changed, error) where changed indicates whether the annotation was actually updated.
func (plugin *NvidiaDevicePlugin) RegisterInAnnotation() (bool, error) {
	devices, err := plugin.getAPIDevices()
	if err != nil {
		klog.ErrorS(err, "failed to get API devices", "operatingMode", plugin.operatingMode)
		return false, err
	}

	// Log compact summary at V(3); full details at V(5)
	klog.V(3).Infof("Discovered %d device(s) for registration", len(*devices))
	klog.V(5).InfoS("Device details", "devices", devices)

	annos := make(map[string]string)
	node, err := util.GetNodeWithContext(plugin.operationContext(), util.NodeName)
	if err != nil {
		klog.Errorln("get node error", err.Error())
		return false, err
	}
	if plugin.schedulerConfig.ReportNodeCapacity != nil && *plugin.schedulerConfig.ReportNodeCapacity {
		var totalMemory int64
		var totalCores int64
		for _, dev := range *devices {
			if dev.Health {
				totalMemory += dev.Devmem
				totalCores += dev.Devcore
			}
		}
		memName := plugin.schedulerConfig.ResourceMemoryName
		if memName == "" {
			memName = "nvidia.com/gpumem"
		}
		coreName := plugin.schedulerConfig.ResourceCoreName
		if coreName == "" {
			coreName = "nvidia.com/gpucores"
		}
		resList := corev1.ResourceList{
			corev1.ResourceName(memName):  *resource.NewQuantity(totalMemory, resource.DecimalSI),
			corev1.ResourceName(coreName): *resource.NewQuantity(totalCores, resource.DecimalSI),
		}
		if !nodeCapacityMatches(node, resList) {
			klog.Infof("Updating node status capacity with memory/core resources: %v", resList)
			if patchErr := util.PatchNodeStatusCapacityWithContext(plugin.operationContext(), node, resList); patchErr != nil {
				klog.Errorf("failed to patch node status capacity: %v", patchErr)
			}
		}
	}

	var encodeddevices string
	if plugin.operatingMode == nvidia.CgroupMode {
		data, err := json.Marshal(*devices)
		if err != nil {
			return false, fmt.Errorf("marshal cgroup device registration: %w", err)
		}
		encodeddevices = string(data)
	} else {
		encodeddevices = device.MarshalNodeDevices(*devices)
	}
	topologyEnabled := os.Getenv("ENABLE_TOPOLOGY_SCORE") == "true"
	// The score annotation is patched with the inventory, so it can be deleted
	// or overwritten the same way. Compare it with the last score this plugin
	// patched rather than recomputing it on every pass.
	scoreCurrent := !topologyEnabled || plugin.topologyScoreCache == "" ||
		node.Annotations[nvidia.RegisterGPUPairScore] == plugin.topologyScoreCache
	if encodeddevices == plugin.deviceCache && node.Annotations[nvidia.RegisterAnnos] == encodeddevices && scoreCurrent {
		klog.V(3).Info("Device info unchanged, skipping annotation update")
		return false, nil
	}

	var data []byte
	if topologyEnabled && len(*devices) == 0 {
		// NVML topology discovery fails when the last GPU is lost. Publish
		// the empty inventory and clear its scores in the same patch.
		data = []byte("[]")
	} else if topologyEnabled {
		gpuScore, hasAsymmetry, err := plugin.topologyScore(device.GetDevicesUUIDList(*devices))
		if err != nil {
			klog.ErrorS(err, "calculate gpu topo score error")
			return false, err
		}
		if hasAsymmetry {
			util.EmitNodeWarningEventWithContext(plugin.operationContext(), node, "AsymmetricGPUP2PLink",
				"One or more GPU pairs on this node have asymmetric P2P link data; "+
					"affected pairs scored 0 (possible NVLink hardware or driver issue)",
				time.Hour)
		}
		data, err = json.Marshal(gpuScore)
		if err != nil {
			klog.ErrorS(err, "marshal gpu score error.")
			return false, err
		}
	}
	klog.V(4).InfoS("patch nvidia topo score to node", "hami.io/node-nvidia-score", string(data))
	annos[nvidia.RegisterAnnos] = encodeddevices
	if len(data) > 0 {
		annos[nvidia.RegisterGPUPairScore] = string(data)
	}
	klog.Infof("Updating node annotations with %d device(s)", len(*devices))
	klog.V(3).Infof("Annotation content: %v", annos)
	err = util.PatchNodeAnnotationsWithContext(plugin.operationContext(), node, annos)
	if err != nil {
		klog.Errorln("patch node error", err.Error())
		util.EmitNodeWarningEventWithContext(plugin.operationContext(), node, "RegistrationFailed",
			fmt.Sprintf("Failed to patch node annotation: %v", err),
			10*time.Minute)
		return true, err
	}
	plugin.deviceCache = encodeddevices
	plugin.topologyScoreCache = string(data)
	return true, nil
}

func (plugin *NvidiaDevicePlugin) WatchAndRegister(disableNVML <-chan bool, ackDisableWatchAndRegister chan<- bool) {
	ctx := plugin.operationContext()
	klog.Info("Starting WatchAndRegister")
	errorSleepInterval := time.Second * 5
	successSleepInterval := time.Second * 30
	var disableWatchAndRegister bool
	for {
		select {
		case <-ctx.Done():
			return
		case disable := <-disableNVML:
			if disable {
				// when received disableNVML signal, stop the watch and register all the time
				klog.Info("Received disableNVML signal, stopping WatchAndRegister")
				disableWatchAndRegister = true
			} else {
				// when received enableNVML signal, start the watch and register again
				klog.Info("Received enableNVML signal, resuming WatchAndRegister")
				disableWatchAndRegister = false
			}

		default:
		}
		if disableWatchAndRegister {
			klog.V(3).Info("WatchAndRegister is disabled, sleeping")
			select {
			case ackDisableWatchAndRegister <- true:
			case <-ctx.Done():
				return
			}
			if !plugin.waitForRegistration(ctx, successSleepInterval) {
				return
			}
			continue
		}
		changed, err := plugin.RegisterInAnnotation()
		if err != nil {
			klog.Errorf("Failed to register annotation: %v. Retrying in %v...", err, errorSleepInterval)
			if !plugin.waitForRegistration(ctx, errorSleepInterval) {
				return
			}
		} else {
			if changed {
				klog.Infof("Successfully updated node annotation. Next check in %v...", successSleepInterval)
			} else {
				klog.V(3).Infof("No device changes detected. Next check in %v...", successSleepInterval)
			}
			if !plugin.waitForRegistration(ctx, successSleepInterval) {
				return
			}
		}
	}
}

func (plugin *NvidiaDevicePlugin) topologyScore(available []string) (nvidia.ListDeviceScore, bool, error) {
	if plugin.migMgr != nil && plugin.operatingMode != nvidia.RemoteMode {
		done, err := plugin.migMgr.beginOperation()
		if err != nil {
			return nil, false, fmt.Errorf("query GPU topology (operating mode %q): %w", plugin.operatingMode, err)
		}
		defer done()
		return nvidia.CalculateGPUScoreWithNVML(plugin.migMgr.nvmllib, available)
	}
	if plugin.operatingMode == nvidia.MigMode {
		return nil, false, fmt.Errorf("MIG manager is not configured")
	}
	return calculateGPUScore(available)
}

func (plugin *NvidiaDevicePlugin) waitForRegistration(ctx context.Context, interval time.Duration) bool {
	health := plugin.health
	if plugin.operatingMode != nvidia.RemoteMode {
		health = nil // ListAndWatch owns this channel for local devices.
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		case d := <-health:
			if !plugin.remoteUnhealthy[d.ID] {
				plugin.remoteUnhealthy[d.ID] = true
				return true
			}
		}
	}
}
