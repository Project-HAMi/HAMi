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

package rm

import (
	"fmt"
	"sort"
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvlib/pkg/nvlib/info"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/stretchr/testify/require"

	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

type fakeGPUInfo struct{ index int }

func (f fakeGPUInfo) GetUUID() (string, error)              { return fmt.Sprintf("GPU-%d", f.index), nil }
func (f fakeGPUInfo) GetPaths() ([]string, error)           { return nil, nil }
func (f fakeGPUInfo) GetNumaNode() (bool, int, error)       { return false, 0, nil }
func (f fakeGPUInfo) GetTotalMemory() (uint64, error)       { return 0, nil }
func (f fakeGPUInfo) GetComputeCapability() (string, error) { return "8.0", nil }

// unusableGPULib returns an NVML mock with four GPUs without MIG support.
// GPUs in faulty fail with handleRet on the handle lookup, or with migModeRet
// on GetMigMode.
func unusableGPULib(handleRet, migModeRet nvml.Return, faulty ...int) nvml.Interface {
	isFaulty := map[int]bool{}
	for _, i := range faulty {
		isFaulty[i] = true
	}
	devices := make([]*nvmlmock.Device, 4)
	for i := range devices {
		modeRet := nvml.ERROR_NOT_SUPPORTED
		if isFaulty[i] && migModeRet != nvml.SUCCESS {
			modeRet = migModeRet
		}
		devices[i] = &nvmlmock.Device{
			GetNameFunc:                  func() (string, nvml.Return) { return "NVIDIA A100-SXM4-80GB", nvml.SUCCESS },
			GetMigModeFunc:               func() (int, int, nvml.Return) { return 0, 0, modeRet },
			GetUUIDFunc:                  func() (string, nvml.Return) { return fmt.Sprintf("GPU-%d", i), nvml.SUCCESS },
			GetMinorNumberFunc:           func() (int, nvml.Return) { return i, nvml.SUCCESS },
			GetPciInfoFunc:               func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS },
			GetMemoryInfoFunc:            func() (nvml.Memory, nvml.Return) { return nvml.Memory{}, nvml.SUCCESS },
			GetCudaComputeCapabilityFunc: func() (int, int, nvml.Return) { return 8, 0, nvml.SUCCESS },
		}
	}
	return &nvmlmock.Interface{
		InitFunc:           func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:       func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return len(devices), nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if isFaulty[i] && handleRet != nvml.SUCCESS {
				return nil, handleRet
			}
			return devices[i], nvml.SUCCESS
		},
	}
}

func buildUnusableGPUDeviceMap(t *testing.T, lib nvml.Interface, migStrategy string) (DeviceMap, error) {
	t.Helper()
	resources := spec.Resources{}
	require.NoError(t, resources.AddGPUResource("*", "gpu"))
	require.NoError(t, resources.AddMIGResource("*", "gpu"))
	b := deviceMapBuilder{
		Interface:           nvidia.NewUsableDevices(lib, device.New(lib, device.WithVerifySymbols(false))),
		migStrategy:         &migStrategy,
		resources:           &resources,
		replicatedResources: &spec.ReplicatedResources{},
		newGPUDevice: func(i int, _ nvml.Device) (string, deviceInfo) {
			return fmt.Sprintf("%d", i), fakeGPUInfo{i}
		},
	}
	return b.build()
}

func deviceMapIndices(m DeviceMap) []string {
	var out []string
	for _, devices := range m {
		for _, d := range devices {
			out = append(out, d.Index)
		}
	}
	sort.Strings(out)
	return out
}

func TestDeviceMapSkipsUnusableGPU(t *testing.T) {
	for _, strategy := range []string{spec.MigStrategyNone, spec.MigStrategySingle, spec.MigStrategyMixed} {
		for name, lib := range map[string]nvml.Interface{
			"handle lost":             unusableGPULib(nvml.ERROR_GPU_IS_LOST, nvml.SUCCESS, 1),
			"handle unknown":          unusableGPULib(nvml.ERROR_UNKNOWN, nvml.SUCCESS, 1),
			"mig mode reset required": unusableGPULib(nvml.SUCCESS, nvml.ERROR_RESET_REQUIRED, 1),
		} {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				m, err := buildUnusableGPUDeviceMap(t, lib, strategy)
				require.NoError(t, err)
				require.Equal(t, []string{"0", "2", "3"}, deviceMapIndices(m))
			})
		}
	}
}

func TestDeviceMapFailsOnOtherErrors(t *testing.T) {
	_, err := buildUnusableGPUDeviceMap(t, unusableGPULib(nvml.ERROR_NO_PERMISSION, nvml.SUCCESS, 1), spec.MigStrategyNone)
	require.ErrorContains(t, err, "error getting device handle for index '1'")
}

func TestDeviceMapFailsWithoutUsableGPU(t *testing.T) {
	_, err := buildUnusableGPUDeviceMap(t, unusableGPULib(nvml.ERROR_GPU_IS_LOST, nvml.SUCCESS, 0, 1, 2, 3), spec.MigStrategyNone)
	require.ErrorContains(t, err, "no usable GPU")
}

func TestUsableDevicesVisitMigProfilesSkipsUnusableGPU(t *testing.T) {
	lib := unusableGPULib(nvml.ERROR_GPU_IS_LOST, nvml.SUCCESS, 1)
	err := nvidia.NewUsableDevices(lib, device.New(lib, device.WithVerifySymbols(false))).
		VisitMigProfiles(func(device.MigProfile) error { return nil })
	require.NoError(t, err)

	// Without the wrapper, go-nvlib stops at the lost GPU.
	err = device.New(lib, device.WithVerifySymbols(false)).
		VisitMigProfiles(func(device.MigProfile) error { return nil })
	require.Error(t, err)
}

type nvmlInfo struct{ info.Interface }

func (nvmlInfo) ResolvePlatform() info.Platform { return info.PlatformNVML }
func (nvmlInfo) HasNvml() (bool, string)        { return true, "" }

func TestNewDeviceMapSkipsUnusableGPU(t *testing.T) {
	lib := unusableGPULib(nvml.ERROR_GPU_IS_LOST, nvml.SUCCESS, 1)
	none := spec.MigStrategyNone
	config := &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{MigStrategy: &none}}}
	require.NoError(t, config.Resources.AddGPUResource("*", "gpu"))
	m, err := NewDeviceMap(nvmlInfo{}, lib, device.New(lib, device.WithVerifySymbols(false)), config)
	require.NoError(t, err)
	require.Equal(t, []string{"0", "2", "3"}, deviceMapIndices(m))
}

func TestAddDefaultResourcesToConfigSkipsUnusableGPU(t *testing.T) {
	lib := unusableGPULib(nvml.ERROR_GPU_IS_LOST, nvml.SUCCESS, 1)
	mixed, failOnInitError, resourceName := spec.MigStrategyMixed, true, "nvidia.com/gpu"
	config := &nvidia.DeviceConfig{
		Config:       &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{MigStrategy: &mixed, FailOnInitError: &failOnInitError}}},
		ResourceName: &resourceName,
	}
	require.NoError(t, AddDefaultResourcesToConfig(nvmlInfo{}, lib, device.New(lib, device.WithVerifySymbols(false)), config))
}
