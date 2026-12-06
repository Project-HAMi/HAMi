/*
 * Copyright (c) 2026, HAMi.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package plugin

import (
	"errors"
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/nvmlutil"
	"k8s.io/klog/v2"
)

var orderedMIGProfiles = []string{"1g", "2g", "3g", "4g", "6g", "7g", "8g"}

// RestoreAllocations rebuilds manager state from the actual NVML GI/CI layout.
// Active Pod allocations must be adopted before this call. Unknown instances
// are preserved unless adoptExisting is explicitly enabled for a HAMi-exclusive
// MIG layout.
func (m *MigInstanceManager) RestoreAllocations(deviceCount int, inUse map[int]struct{}, owned map[string]migOwnershipRecord, adoptExisting bool) error {
	done, err := m.beginOperation()
	if err != nil {
		return err
	}
	defer done()

	for gpuIndex := 0; gpuIndex < deviceCount; gpuIndex++ {
		lk := m.gpuLock(gpuIndex)
		lk.Lock()
		_, busy := inUse[gpuIndex]
		// Do not discard persisted ownership if an inaccessible GPU could own it.
		if _, err := m.migCurrentlyEnabled(gpuIndex); err != nil {
			lk.Unlock()
			var ret nvml.Return
			if !busy && errors.As(err, &ret) && nvmlutil.IsUnavailable(ret) && m.ownershipOnAccessibleGPUs(owned, gpuIndex, deviceCount) {
				klog.Warningf("Skipping unavailable GPU %d during MIG recovery: %v", gpuIndex, err)
				continue
			}
			return err
		}
		if !busy {
			if err := m.ensureMigModeEnabled(gpuIndex); err != nil {
				lk.Unlock()
				return err
			}
		}
		dev, err := m.deviceHandleByIndex(gpuIndex)
		if err != nil {
			lk.Unlock()
			return err
		}
		current, _, ret := dev.GetMigMode()
		if ret == nvml.ERROR_NOT_SUPPORTED {
			lk.Unlock()
			continue
		}
		if ret != nvml.SUCCESS {
			lk.Unlock()
			return fmt.Errorf("gpu %d get MIG mode during recovery: %s", gpuIndex, nvml.ErrorString(ret))
		}
		if current != nvml.DEVICE_MIG_ENABLE {
			lk.Unlock()
			continue
		}
		if err := m.restoreGPUAllocationsLocked(gpuIndex, dev, owned, adoptExisting, !busy); err != nil {
			lk.Unlock()
			return err
		}
		lk.Unlock()
	}
	return nil
}

// ownershipOnAccessibleGPUs verifies that none of the persisted records could
// belong to an inaccessible GPU. An unresolved parent remains a hard blocker.
func (m *MigInstanceManager) ownershipOnAccessibleGPUs(owned map[string]migOwnershipRecord, unavailableIndex, deviceCount int) bool {
	checked := make(map[string]bool)
	for _, record := range owned {
		parent := record.ParentGPUUUID
		if parent == "" {
			return false
		}
		if checked[parent] {
			continue
		}
		dev, ret := m.nvmllib.DeviceGetHandleByUUID(parent)
		if ret != nvml.SUCCESS {
			return false
		}
		index, ret := dev.GetIndex()
		if ret != nvml.SUCCESS || index < 0 || index >= deviceCount || index == unavailableIndex {
			return false
		}
		byIndex, ret := m.nvmllib.DeviceGetHandleByIndex(index)
		if ret != nvml.SUCCESS {
			return false
		}
		actual, ret := byIndex.GetUUID()
		if ret != nvml.SUCCESS || actual != parent {
			return false
		}
		checked[parent] = true
	}
	return true
}

func (m *MigInstanceManager) restoreGPUAllocationsLocked(gpuIndex int, dev nvml.Device, owned map[string]migOwnershipRecord, adoptExisting, allowOrphanCleanup bool) error {
	for _, profile := range orderedMIGProfiles {
		profileInfo, ret := dev.GetGpuInstanceProfileInfo(profileNameToGIProfileID[profile])
		if ret == nvml.ERROR_NOT_SUPPORTED || ret == nvml.ERROR_INVALID_ARGUMENT {
			continue
		}
		if ret != nvml.SUCCESS {
			return fmt.Errorf("get GI profile %s on gpu %d during recovery: %s", profile, gpuIndex, nvml.ErrorString(ret))
		}
		instances, ret := dev.GetGpuInstances(&profileInfo)
		if ret == nvml.ERROR_NOT_SUPPORTED || ret == nvml.ERROR_INVALID_ARGUMENT {
			continue
		}
		if ret != nvml.SUCCESS {
			return fmt.Errorf("list GI profile %s on gpu %d during recovery: %s", profile, gpuIndex, nvml.ErrorString(ret))
		}
		for _, gi := range instances {
			giInfo, ret := gi.GetInfo()
			if ret != nvml.SUCCESS {
				return fmt.Errorf("get GI info on gpu %d during recovery: %s", gpuIndex, nvml.ErrorString(ret))
			}
			ciInfo, found, err := liveComputeInstance(gi)
			if err != nil {
				return fmt.Errorf("recover GI %d on gpu %d: %w", giInfo.Id, gpuIndex, err)
			}
			if !found {
				if !adoptExisting || !allowOrphanCleanup {
					klog.InfoS("preserved unowned or busy MIG GPU instance without compute instance", "gpu", gpuIndex, "gpuInstanceID", giInfo.Id)
					continue
				}
				if ret := gi.Destroy(); ret != nvml.SUCCESS && ret != nvml.ERROR_NOT_FOUND {
					return fmt.Errorf("destroy orphan GI %d on gpu %d during recovery: %s", giInfo.Id, gpuIndex, nvml.ErrorString(ret))
				}
				klog.InfoS("destroyed orphan MIG GPU instance without compute instance", "gpu", gpuIndex, "gpuInstanceID", giInfo.Id)
				continue
			}
			migUUID, err := findMigUUIDForGI(dev, giInfo.Id)
			if err != nil {
				return err
			}
			ownership, hamiOwned := owned[migUUID]
			if hamiOwned {
				if ownership.MIGUUID != migUUID {
					return fmt.Errorf("persisted ownership UUID %q does not match live MIG UUID %q", ownership.MIGUUID, migUUID)
				}
				parentUUID, ret := dev.GetUUID()
				if ret != nvml.SUCCESS {
					return fmt.Errorf("get parent GPU UUID for owned MIG instance %s: %s", migUUID, nvml.ErrorString(ret))
				}
				if err := validateRecoveredMIGOwnership(ownership, parentUUID, profile, giInfo, ciInfo); err != nil {
					return err
				}
			}

			m.mu.Lock()
			if existingKey, ok := m.byAllocationMigUUID[migUUID]; ok {
				existing := m.byAllocation[existingKey]
				valid := existing != nil && existing.GIID == giInfo.Id && existing.CIID == ciInfo.Id && existing.Placement == giInfo.Placement
				m.mu.Unlock()
				if !valid {
					return fmt.Errorf("recovered MIG identity %s conflicts with active allocation", migUUID)
				}
				continue
			}
			if !hamiOwned && !adoptExisting {
				m.mu.Unlock()
				klog.InfoS("preserved unowned MIG allocation during recovery", "uuid", migUUID, "gpu", gpuIndex, "profile", profile, "start", giInfo.Placement.Start)
				continue
			}
			recoveredProfile := profile
			if hamiOwned {
				recoveredProfile = ownership.Profile
			}
			key := allocationKey(gpuIndex, recoveredProfile, giInfo.Placement)
			if existing := m.byAllocation[key]; existing != nil {
				m.mu.Unlock()
				return fmt.Errorf("recovered MIG allocation conflicts at gpu %d profile=%s placement=%+v", gpuIndex, profile, giInfo.Placement)
			}
			m.byAllocation[key] = &migInstance{
				Profile: profile, Placement: giInfo.Placement, GIID: giInfo.Id, CIID: ciInfo.Id,
				MigUUID: migUUID, State: migInstanceIdle, LastUsed: m.now(),
			}
			m.byAllocationMigUUID[migUUID] = key
			m.mu.Unlock()
			klog.InfoS("restored idle MIG allocation from NVML", "uuid", migUUID, "gpu", gpuIndex, "profile", profile, "start", giInfo.Placement.Start)
		}
	}
	return nil
}

func validateRecoveredMIGOwnership(record migOwnershipRecord, parentUUID, profile string, gi nvml.GpuInstanceInfo, ci nvml.ComputeInstanceInfo) error {
	if err := validateMIGOwnershipRecord(record); err != nil {
		return fmt.Errorf("validate ownership of MIG instance %s: %w", record.MIGUUID, err)
	}
	wantPlacement := migOwnershipPlacement{Start: gi.Placement.Start, Size: gi.Placement.Size}
	if record.ParentGPUUUID != parentUUID || profileSliceKey(record.Profile) != profile || record.Placement != wantPlacement ||
		record.GPUInstanceID != gi.Id || record.ComputeInstanceID != ci.Id {
		return fmt.Errorf("persisted ownership for MIG instance %s does not match the live NVML geometry", record.MIGUUID)
	}
	return nil
}

func liveComputeInstance(gi nvml.GpuInstance) (nvml.ComputeInstanceInfo, bool, error) {
	var found *nvml.ComputeInstanceInfo
	inspected := false
	for profileID := 0; profileID < nvml.COMPUTE_INSTANCE_PROFILE_COUNT; profileID++ {
		profileInfo, ret := gi.GetComputeInstanceProfileInfo(profileID, nvml.COMPUTE_INSTANCE_ENGINE_PROFILE_SHARED)
		if ret == nvml.ERROR_NOT_SUPPORTED || ret == nvml.ERROR_INVALID_ARGUMENT {
			continue
		}
		if ret != nvml.SUCCESS {
			return nvml.ComputeInstanceInfo{}, false, fmt.Errorf("get CI profile %d: %s", profileID, nvml.ErrorString(ret))
		}
		instances, ret := gi.GetComputeInstances(&profileInfo)
		if ret == nvml.ERROR_NOT_SUPPORTED || ret == nvml.ERROR_INVALID_ARGUMENT {
			continue
		}
		if ret != nvml.SUCCESS {
			return nvml.ComputeInstanceInfo{}, false, fmt.Errorf("list CI profile %d: %s", profileID, nvml.ErrorString(ret))
		}
		inspected = true
		for _, ci := range instances {
			info, ret := ci.GetInfo()
			if ret != nvml.SUCCESS {
				return nvml.ComputeInstanceInfo{}, false, fmt.Errorf("get CI info: %s", nvml.ErrorString(ret))
			}
			if found != nil && found.Id != info.Id {
				return nvml.ComputeInstanceInfo{}, false, fmt.Errorf("multiple compute instances are not supported in one dynamic MIG GI")
			}
			copy := info
			found = &copy
		}
	}
	if found == nil {
		if !inspected {
			return nvml.ComputeInstanceInfo{}, false, fmt.Errorf("no supported compute instance profile could be inspected")
		}
		return nvml.ComputeInstanceInfo{}, false, nil
	}
	return *found, true, nil
}
