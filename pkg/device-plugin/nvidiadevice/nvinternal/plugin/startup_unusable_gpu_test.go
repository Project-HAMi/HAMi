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

package plugin

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
)

// noServedGPUs is a resource map without full GPUs.
var noServedGPUs = &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return nil }}

// unusableGPUFault describes how GPU 1 of four fails.
type unusableGPUFault struct {
	handle, name, migMode nvml.Return
	migEnabledGPU         int
}

// unusableGPUManager returns a manager over four GPUs without MIG, where GPU 1
// fails as described by fault. GPU migEnabledGPU reports MIG enabled when > 0.
func unusableGPUManager(t *testing.T, fault unusableGPUFault, faultyGPUs ...int) *MigInstanceManager {
	t.Helper()
	if len(faultyGPUs) == 0 {
		faultyGPUs = []int{1}
	}
	faulty := map[int]bool{}
	for _, i := range faultyGPUs {
		faulty[i] = true
	}
	ret := func(i int, r nvml.Return) nvml.Return {
		if faulty[i] && r != nvml.SUCCESS {
			return r
		}
		return nvml.SUCCESS
	}
	devices := make([]*nvmlmock.Device, 4)
	for i := range devices {
		mode := nvml.DEVICE_MIG_DISABLE
		if fault.migEnabledGPU > 0 && i == fault.migEnabledGPU {
			mode = nvml.DEVICE_MIG_ENABLE
		}
		devices[i] = &nvmlmock.Device{
			GetNameFunc: func() (string, nvml.Return) {
				return "NVIDIA A100-SXM4-80GB", ret(i, fault.name)
			},
			GetMigModeFunc: func() (int, int, nvml.Return) {
				return mode, mode, ret(i, fault.migMode)
			},
		}
	}
	manager := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc:           func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:       func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return len(devices), nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if r := ret(i, fault.handle); r != nvml.SUCCESS {
				return nil, r
			}
			return devices[i], nvml.SUCCESS
		},
	})
	require.NoError(t, manager.Init())
	t.Cleanup(manager.Shutdown)
	return manager
}

func TestDeviceInventorySkipsUnusableGPU(t *testing.T) {
	for name, fault := range map[string]unusableGPUFault{
		"handle lost":         {handle: nvml.ERROR_GPU_IS_LOST},
		"handle unknown":      {handle: nvml.ERROR_UNKNOWN},
		"handle power":        {handle: nvml.ERROR_INSUFFICIENT_POWER},
		"handle irq":          {handle: nvml.ERROR_IRQ_ISSUE},
		"name lost":           {name: nvml.ERROR_GPU_IS_LOST},
		"name reset required": {name: nvml.ERROR_RESET_REQUIRED},
	} {
		t.Run(name, func(t *testing.T) {
			count, names, err := unusableGPUManager(t, fault).deviceInventory()
			require.NoError(t, err)
			require.Equal(t, 4, count)
			require.Equal(t, []string{"NVIDIA A100-SXM4-80GB", "", "NVIDIA A100-SXM4-80GB", "NVIDIA A100-SXM4-80GB"}, names)
		})
	}
}

func TestDeviceInventoryFailsOnOtherErrors(t *testing.T) {
	_, _, err := unusableGPUManager(t, unusableGPUFault{handle: nvml.ERROR_NO_PERMISSION}).deviceInventory()
	require.ErrorContains(t, err, "get device 1:")
	_, _, err = unusableGPUManager(t, unusableGPUFault{name: nvml.ERROR_NO_PERMISSION}).deviceInventory()
	require.ErrorContains(t, err, "get device 1 name")
}

func TestDeviceInventoryFailsWithoutUsableGPU(t *testing.T) {
	_, _, err := unusableGPUManager(t, unusableGPUFault{handle: nvml.ERROR_GPU_IS_LOST}, 0, 1, 2, 3).deviceInventory()
	require.ErrorContains(t, err, "no usable GPU")
}

func TestNeedsMigDisableSkipsUnusableGPU(t *testing.T) {
	for name, fault := range map[string]unusableGPUFault{
		"mig mode reset required": {migMode: nvml.ERROR_RESET_REQUIRED},
		"mig mode lost":           {migMode: nvml.ERROR_GPU_IS_LOST},
		"mig mode unknown":        {migMode: nvml.ERROR_UNKNOWN},
		"handle lost":             {handle: nvml.ERROR_GPU_IS_LOST},
	} {
		t.Run(name, func(t *testing.T) {
			needsDisable, err := unusableGPUManager(t, fault).needsMigDisable(4, nil)
			require.NoError(t, err)
			require.False(t, needsDisable)

			// MIG on a healthy GPU is still reported.
			fault.migEnabledGPU = 2
			needsDisable, err = unusableGPUManager(t, fault).needsMigDisable(4, nil)
			require.NoError(t, err)
			require.True(t, needsDisable)
		})
	}
}

func TestNeedsMigDisableFailsOnOtherErrors(t *testing.T) {
	_, err := unusableGPUManager(t, unusableGPUFault{migMode: nvml.ERROR_NO_PERMISSION}).needsMigDisable(4, nil)
	require.ErrorContains(t, err, "gpu 1 get mig mode")
}

func TestNeedsMigDisableFailsWithoutUsableGPU(t *testing.T) {
	_, err := unusableGPUManager(t, unusableGPUFault{migMode: nvml.ERROR_RESET_REQUIRED}, 0, 1, 2, 3).needsMigDisable(4, nil)
	require.ErrorContains(t, err, "no usable GPU")
}

func TestDisableIdleGPUsSkipsUnusableGPU(t *testing.T) {
	fault := unusableGPUFault{migMode: nvml.ERROR_RESET_REQUIRED}

	disabled, err := unusableGPUManager(t, fault).DisableIdleGPUs(4, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []int{0, 2, 3}, disabled)

	// Allocation detection failed, so every GPU is treated as in use.
	inUse := map[int]struct{}{0: {}, 1: {}, 2: {}, 3: {}}
	disabled, err = unusableGPUManager(t, fault).DisableIdleGPUs(4, inUse, nil)
	require.NoError(t, err)
	require.Empty(t, disabled)

	_, err = unusableGPUManager(t, unusableGPUFault{migMode: nvml.ERROR_NO_PERMISSION}).DisableIdleGPUs(4, nil, nil)
	require.ErrorContains(t, err, "gpu 1 get mig mode")
}

func TestRestoreAllocationsSkipsUnusableGPU(t *testing.T) {
	// GPU 1 is idle, so recovery would try to enable MIG on it.
	inUse := map[int]struct{}{0: {}, 2: {}, 3: {}}
	for name, fault := range map[string]unusableGPUFault{
		"handle lost":             {handle: nvml.ERROR_GPU_IS_LOST},
		"mig mode reset required": {migMode: nvml.ERROR_RESET_REQUIRED},
		"mig mode unknown":        {migMode: nvml.ERROR_UNKNOWN},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, unusableGPUManager(t, fault).RestoreAllocations(4, inUse, nil, nil, false))
		})
	}
}

func TestRestoreAllocationsFailsOnOtherErrors(t *testing.T) {
	inUse := map[int]struct{}{0: {}, 2: {}, 3: {}}
	err := unusableGPUManager(t, unusableGPUFault{migMode: nvml.ERROR_NO_PERMISSION}).RestoreAllocations(4, inUse, nil, nil, false)
	require.ErrorContains(t, err, "gpu 1 get mig mode")
}

func TestRestoreAllocationsFailsWithoutUsableGPU(t *testing.T) {
	err := unusableGPUManager(t, unusableGPUFault{handle: nvml.ERROR_GPU_IS_LOST}, 0, 1, 2, 3).RestoreAllocations(4, nil, nil, nil, false)
	require.ErrorContains(t, err, "no usable GPU")
}

func TestStartupWalksFailOnServedUnusableGPU(t *testing.T) {
	// GPU 1 is in the resource map, so its MIG mode must be verified.
	served := map[int]struct{}{0: {}, 1: {}, 2: {}, 3: {}}
	fault := unusableGPUFault{migMode: nvml.ERROR_RESET_REQUIRED}
	_, err := unusableGPUManager(t, fault).needsMigDisable(4, served)
	require.ErrorContains(t, err, "gpu 1 get mig mode")
	_, err = unusableGPUManager(t, fault).DisableIdleGPUs(4, nil, served)
	require.ErrorContains(t, err, "gpu 1 get mig mode")
	err = unusableGPUManager(t, fault).RestoreAllocations(4, map[int]struct{}{0: {}, 2: {}, 3: {}}, served, nil, false)
	require.ErrorContains(t, err, "gpu 1 get mig mode")
}

func TestDisableIdleGPUsFailsWhenQueryFailsOnce(t *testing.T) {
	// The first MIG mode query fails, a second one would succeed.
	queries := 0
	dev := &nvmlmock.Device{GetMigModeFunc: func() (int, int, nvml.Return) {
		queries++
		if queries == 1 {
			return 0, 0, nvml.ERROR_NO_PERMISSION
		}
		return nvml.DEVICE_MIG_DISABLE, nvml.DEVICE_MIG_DISABLE, nvml.SUCCESS
	}}
	manager := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return dev, nvml.SUCCESS },
	})
	require.NoError(t, manager.Init())
	t.Cleanup(manager.Shutdown)
	_, err := manager.DisableIdleGPUs(1, nil, nil)
	require.ErrorContains(t, err, "gpu 0 get mig mode")
}

func TestRestoreAllocationsUsesHandleCheckedAfterSet(t *testing.T) {
	// GPU 0 is idle: recovery enables MIG on it, and a third handle lookup
	// would report it lost. GPU 1 is in use and has no MIG.
	mode, gpu0Lookups := nvml.DEVICE_MIG_DISABLE, 0
	devices := []*nvmlmock.Device{{
		GetMigModeFunc: func() (int, int, nvml.Return) { return mode, mode, nvml.SUCCESS },
		SetMigModeFunc: func(m int) (nvml.Return, nvml.Return) {
			mode = m
			return nvml.SUCCESS, nvml.SUCCESS
		},
		GetGpuInstanceProfileInfoFunc: func(int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
			return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NO_PERMISSION
		},
	}, {
		GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
	}}
	manager := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc:     func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				gpu0Lookups++
				if gpu0Lookups > 2 {
					return nil, nvml.ERROR_GPU_IS_LOST
				}
			}
			return devices[i], nvml.SUCCESS
		},
	})
	require.NoError(t, manager.Init())
	t.Cleanup(manager.Shutdown)
	err := manager.RestoreAllocations(2, map[int]struct{}{1: {}}, nil, nil, false)
	require.ErrorContains(t, err, "get GI profile 1g on gpu 0 during recovery")
}

func TestMIGStartupRestoreFailsOnServedUnusableGPU(t *testing.T) {
	// GPU 0 is in the resource map and needs a reset. GPU 1 has no MIG.
	devices := []*nvmlmock.Device{
		{GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_RESET_REQUIRED }},
		{GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }},
	}
	for _, d := range devices {
		d.GetComputeRunningProcessesFunc = func() ([]nvml.ProcessInfo, nvml.Return) { return nil, nvml.SUCCESS }
		d.GetGraphicsRunningProcessesFunc = d.GetComputeRunningProcessesFunc
	}
	manager := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc:         func() (int, nvml.Return) { return len(devices), nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) { return devices[i], nvml.SUCCESS },
	})
	require.NoError(t, manager.Init())
	t.Cleanup(manager.Shutdown)
	noPods := func() ([]*corev1.Pod, error) { return nil, nil }
	plugin := &NvidiaDevicePlugin{
		migMgr: manager, migResetDeviceCount: 2,
		rm:           &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{"GPU-0": {Index: "0"}} }},
		listNodePods: noPods, listLiveNodePods: noPods,
	}
	err := plugin.reconcileActiveMigAllocations()
	require.ErrorContains(t, err, "gpu 0 get mig mode")
	require.False(t, plugin.migPrimed)
}

func TestRestoreAllocationsFailsWhenCheckAfterSetFails(t *testing.T) {
	// GPU 0 is idle, so recovery enables MIG on it and then loses its handle.
	// GPU 1 is in use and readable.
	gpu0Lookups := 0
	devices := []*nvmlmock.Device{{
		GetMigModeFunc: func() (int, int, nvml.Return) {
			return nvml.DEVICE_MIG_DISABLE, nvml.DEVICE_MIG_DISABLE, nvml.SUCCESS
		},
		SetMigModeFunc: func(int) (nvml.Return, nvml.Return) { return nvml.SUCCESS, nvml.SUCCESS },
	}, {
		GetMigModeFunc: func() (int, int, nvml.Return) {
			return nvml.DEVICE_MIG_DISABLE, nvml.DEVICE_MIG_DISABLE, nvml.SUCCESS
		},
	}}
	manager := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc:           func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:       func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return len(devices), nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				gpu0Lookups++
				if gpu0Lookups > 1 {
					return nil, nvml.ERROR_GPU_IS_LOST
				}
			}
			return devices[i], nvml.SUCCESS
		},
	})
	require.NoError(t, manager.Init())
	t.Cleanup(manager.Shutdown)
	err := manager.RestoreAllocations(2, map[int]struct{}{1: {}}, nil, nil, false)
	require.ErrorContains(t, err, "gpu 0 verify mig mode after set")
}

func TestApplyStartupMigModeFailsOnServedUnusableGPU(t *testing.T) {
	// GPU 0 is served as a full GPU or through one of its MIG devices.
	for _, index := range []string{"0", "0:1"} {
		t.Run(index, func(t *testing.T) {
			dev := &nvmlmock.Device{GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_RESET_REQUIRED }}
			p, _ := a100HamiCorePlugin(t, dev)
			p.rm = &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{"dev": {Index: index}} }}
			err := p.applyStartupMigMode(1, nil)
			require.ErrorContains(t, err, "gpu 0 get mig mode")
			require.NotContains(t, err.Error(), "no usable GPU")
		})
	}
}
