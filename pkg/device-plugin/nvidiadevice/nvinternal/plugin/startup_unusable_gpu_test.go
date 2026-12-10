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
)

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
			needsDisable, err := unusableGPUManager(t, fault).needsMigDisable(4)
			require.NoError(t, err)
			require.False(t, needsDisable)

			// MIG on a healthy GPU is still reported.
			fault.migEnabledGPU = 2
			needsDisable, err = unusableGPUManager(t, fault).needsMigDisable(4)
			require.NoError(t, err)
			require.True(t, needsDisable)
		})
	}
}

func TestNeedsMigDisableFailsOnOtherErrors(t *testing.T) {
	_, err := unusableGPUManager(t, unusableGPUFault{migMode: nvml.ERROR_NO_PERMISSION}).needsMigDisable(4)
	require.ErrorContains(t, err, "gpu 1 get mig mode")
}

func TestNeedsMigDisableFailsWithoutUsableGPU(t *testing.T) {
	_, err := unusableGPUManager(t, unusableGPUFault{migMode: nvml.ERROR_RESET_REQUIRED}, 0, 1, 2, 3).needsMigDisable(4)
	require.ErrorContains(t, err, "no usable GPU")
}

func TestDisableIdleGPUsSkipsUnusableGPU(t *testing.T) {
	fault := unusableGPUFault{migMode: nvml.ERROR_RESET_REQUIRED}

	disabled, err := unusableGPUManager(t, fault).DisableIdleGPUs(4, nil)
	require.NoError(t, err)
	require.Equal(t, []int{0, 2, 3}, disabled)

	// Allocation detection failed, so every GPU is treated as in use.
	inUse := map[int]struct{}{0: {}, 1: {}, 2: {}, 3: {}}
	disabled, err = unusableGPUManager(t, fault).DisableIdleGPUs(4, inUse)
	require.NoError(t, err)
	require.Empty(t, disabled)

	_, err = unusableGPUManager(t, unusableGPUFault{migMode: nvml.ERROR_NO_PERMISSION}).DisableIdleGPUs(4, nil)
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
			require.NoError(t, unusableGPUManager(t, fault).RestoreAllocations(4, inUse, nil, false))
		})
	}
}

func TestRestoreAllocationsFailsOnOtherErrors(t *testing.T) {
	inUse := map[int]struct{}{0: {}, 2: {}, 3: {}}
	err := unusableGPUManager(t, unusableGPUFault{migMode: nvml.ERROR_NO_PERMISSION}).RestoreAllocations(4, inUse, nil, false)
	require.ErrorContains(t, err, "gpu 1 get mig mode")
}

func TestRestoreAllocationsFailsWithoutUsableGPU(t *testing.T) {
	err := unusableGPUManager(t, unusableGPUFault{handle: nvml.ERROR_GPU_IS_LOST}, 0, 1, 2, 3).RestoreAllocations(4, nil, nil, false)
	require.ErrorContains(t, err, "no usable GPU")
}
