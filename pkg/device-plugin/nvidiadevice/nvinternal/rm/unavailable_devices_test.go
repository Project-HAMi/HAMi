/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */
package rm

import (
	"fmt"
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvlib/pkg/nvlib/info"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	mock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/Project-HAMi/HAMi/pkg/util/nvmlutil"

	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/stretchr/testify/require"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

type unavailableTestDeviceInfo struct{ id string }

func (d unavailableTestDeviceInfo) GetUUID() (string, error)              { return d.id, nil }
func (d unavailableTestDeviceInfo) GetPaths() ([]string, error)           { return []string{"/dev/nvidia"}, nil }
func (d unavailableTestDeviceInfo) GetNumaNode() (bool, int, error)       { return false, 0, nil }
func (d unavailableTestDeviceInfo) GetTotalMemory() (uint64, error)       { return 1024, nil }
func (d unavailableTestDeviceInfo) GetComputeCapability() (string, error) { return "8.0", nil }

func TestUnavailableBuildDeviceMapKeepsHealthyPhysicalIndices(t *testing.T) {
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 3, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 1 {
			return nil, nvml.ERROR_GPU_IS_LOST
		}
		return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}, nvml.SUCCESS
	}}
	skipped := map[int]struct{}{}
	strategy := spec.MigStrategyNone
	b := deviceMapBuilder{Interface: nvmlutil.AvailableDevices{Interface: device.New(lib, device.WithVerifySymbols(false)), NVML: lib, Skipped: skipped, CheckMIGMode: true}, migStrategy: &strategy, resources: &spec.Resources{GPUs: []spec.Resource{{Pattern: "*", Name: "nvidia.com/gpu"}}}, replicatedResources: &spec.ReplicatedResources{}, unavailable: &unavailableDevices{indices: skipped}, newGPUDevice: func(i int, _ nvml.Device) (string, deviceInfo) {
		return fmt.Sprint(i), unavailableTestDeviceInfo{id: fmt.Sprintf("GPU-%d", i)}
	}}
	result, err := b.build()
	require.NoError(t, err)
	require.Len(t, result["nvidia.com/gpu"], 2)
	require.Equal(t, "0", result["nvidia.com/gpu"]["GPU-0"].Index)
	require.Equal(t, "2", result["nvidia.com/gpu"]["GPU-2"].Index)
	require.Contains(t, skipped, 1)
}

type unavailableTestInfo struct{ info.Interface }

func (unavailableTestInfo) ResolvePlatform() info.Platform { return info.PlatformNVML }

func TestUnavailableNVMLResourceManagersDiscoverHealthyDevices(t *testing.T) {
	lib := &mock.Interface{
		InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return 3, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 1 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return &mock.Device{
				GetNameFunc:                  func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
				GetUUIDFunc:                  func() (string, nvml.Return) { return fmt.Sprintf("GPU-%d", i), nvml.SUCCESS },
				GetMigModeFunc:               func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
				GetMinorNumberFunc:           func() (int, nvml.Return) { return i, nvml.SUCCESS },
				GetPciInfoFunc:               func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS },
				GetMemoryInfoFunc:            func() (nvml.Memory, nvml.Return) { return nvml.Memory{Total: 8 << 30}, nvml.SUCCESS },
				GetCudaComputeCapabilityFunc: func() (int, int, nvml.Return) { return 8, 0, nvml.SUCCESS },
			}, nvml.SUCCESS
		},
	}
	strategy := spec.MigStrategyNone
	cfg := &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{MigStrategy: &strategy}}, Resources: spec.Resources{GPUs: []spec.Resource{{Pattern: "*", Name: "nvidia.com/gpu"}}}}
	managers, err := NewNVMLResourceManagers(unavailableTestInfo{}, lib, device.New(lib, device.WithVerifySymbols(false)), cfg)
	require.NoError(t, err)
	require.Len(t, managers, 1)
	devices := managers[0].Devices()
	require.Len(t, devices, 2)
	require.Equal(t, "0", devices["GPU-0"].Index)
	require.Equal(t, "2", devices["GPU-2"].Index)
	require.Equal(t, []string{"/dev/nvidia2"}, devices["GPU-2"].Paths)
	require.Equal(t, "Healthy", devices["GPU-2"].Health)
}

func TestUnavailableRemovesFullAndMIGDevicesForUnavailableParent(t *testing.T) {
	devices := DeviceMap{
		"nvidia.com/gpu": Devices{
			"GPU-0": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0"}, Index: "0"},
			"GPU-1": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-1"}, Index: "1"},
		},
		"nvidia.com/mig": Devices{
			"MIG-1": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "MIG-1"}, Index: "1:2"},
			"MIG-2": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "MIG-2"}, Index: "2:3"},
		},
	}
	require.NoError(t, devices.removeUnavailableParents(map[int]struct{}{1: {}}))
	require.Contains(t, devices["nvidia.com/gpu"], "GPU-0")
	require.NotContains(t, devices["nvidia.com/gpu"], "GPU-1")
	require.NotContains(t, devices["nvidia.com/mig"], "MIG-1")
	require.Contains(t, devices["nvidia.com/mig"], "MIG-2")
	devices["nvidia.com/gpu"]["bad"] = &Device{Index: "invalid"}
	require.Error(t, devices.removeUnavailableParents(map[int]struct{}{1: {}}))
}

func TestUnavailableDiscoveryOmitsGPUUnavailableInLaterPass(t *testing.T) {
	calls := 0
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 1 {
			calls++
			if calls == 2 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
		}
		return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}, nvml.SUCCESS
	}}
	skipped := map[int]struct{}{}
	strategy := spec.MigStrategyMixed
	b := deviceMapBuilder{Interface: nvmlutil.AvailableDevices{Interface: device.New(lib, device.WithVerifySymbols(false)), NVML: lib, Skipped: skipped, CheckMIGMode: true}, migStrategy: &strategy, resources: &spec.Resources{GPUs: []spec.Resource{{Pattern: "*", Name: "nvidia.com/gpu"}}}, replicatedResources: &spec.ReplicatedResources{}, unavailable: &unavailableDevices{indices: skipped}, newGPUDevice: func(i int, _ nvml.Device) (string, deviceInfo) {
		return fmt.Sprint(i), unavailableTestDeviceInfo{id: fmt.Sprintf("GPU-%d", i)}
	}}
	result, err := b.build()
	require.NoError(t, err)
	require.Contains(t, result["nvidia.com/gpu"], "GPU-0")
	require.NotContains(t, result["nvidia.com/gpu"], "GPU-1")
	require.GreaterOrEqual(t, calls, 3)
}

func TestUnavailableDiscoverySkipsUnavailableMIGMode(t *testing.T) {
	for _, strategy := range []string{spec.MigStrategyNone, spec.MigStrategySingle, spec.MigStrategyMixed} {
		for _, failure := range []nvml.Return{nvml.ERROR_GPU_IS_LOST, nvml.ERROR_RESET_REQUIRED} {
			t.Run(string(strategy)+"/"+failure.Error(), func(t *testing.T) {
				lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 3, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
					return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) {
						if i == 1 {
							return 0, 0, failure
						}
						return 0, 0, nvml.ERROR_NOT_SUPPORTED
					}}, nvml.SUCCESS
				}}
				skipped := map[int]struct{}{}
				b := deviceMapBuilder{Interface: nvmlutil.AvailableDevices{Interface: device.New(lib, device.WithVerifySymbols(false)), NVML: lib, Skipped: skipped, CheckMIGMode: true}, migStrategy: &strategy, resources: &spec.Resources{GPUs: []spec.Resource{{Pattern: "*", Name: "nvidia.com/gpu"}}}, replicatedResources: &spec.ReplicatedResources{}, unavailable: &unavailableDevices{indices: skipped}, newGPUDevice: func(i int, _ nvml.Device) (string, deviceInfo) {
					return fmt.Sprint(i), unavailableTestDeviceInfo{id: fmt.Sprintf("GPU-%d", i)}
				}}
				result, err := b.build()
				require.NoError(t, err)
				require.Len(t, result["nvidia.com/gpu"], 2)
				require.Equal(t, "2", result["nvidia.com/gpu"]["GPU-2"].Index)
				require.Contains(t, skipped, 1)
			})
		}
	}
}

func TestUnavailablePreferredAllocationSkipsLostGPU(t *testing.T) {
	const healthy = "GPU-cccccccc-cccc-cccc-cccc-cccccccccccc"
	gpu := &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetUUIDFunc: func() (string, nvml.Return) { return healthy, nvml.SUCCESS }, GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}
	lib := &mock.Interface{InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS }, DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 0 {
			return nil, nvml.ERROR_GPU_IS_LOST
		}
		return gpu, nvml.SUCCESS
	}}
	r := &nvmlResourceManager{resourceManager: resourceManager{devices: Devices{healthy: &Device{Device: kubeletdevicepluginv1beta1.Device{ID: healthy}, Index: "1"}}}, nvml: lib}
	result, err := r.GetPreferredAllocation([]string{healthy}, nil, 1)
	require.NoError(t, err)
	require.Equal(t, []string{healthy}, result)
}

func TestUnavailablePreferredAllocationPreservesValidation(t *testing.T) {
	const healthy = "GPU-cccccccc-cccc-cccc-cccc-cccccccccccc"
	const missing = "GPU-dddddddd-dddd-dddd-dddd-dddddddddddd"
	status := nvml.ERROR_GPU_IS_LOST
	gpu := &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetUUIDFunc: func() (string, nvml.Return) { return healthy, nvml.SUCCESS }, GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}
	lib := &mock.Interface{InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS }, DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 0 {
			return nil, status
		}
		return gpu, nvml.SUCCESS
	}}
	r := &nvmlResourceManager{resourceManager: resourceManager{devices: Devices{healthy: &Device{Device: kubeletdevicepluginv1beta1.Device{ID: healthy}, Index: "1"}}}, nvml: lib}
	_, err := r.alignedAlloc([]string{healthy}, []string{missing}, 1)
	require.ErrorContains(t, err, "required devices")
	_, err = r.alignedAlloc([]string{missing}, nil, 1)
	require.ErrorContains(t, err, "available devices")
	status = nvml.ERROR_NO_PERMISSION
	_, err = r.alignedAlloc([]string{healthy}, nil, 1)
	require.ErrorContains(t, err, "ERROR_NO_PERMISSION")
}

func TestUnavailableRemovingUnavailableParentsPreservesAndPrunesResources(t *testing.T) {
	devices := DeviceMap{"nvidia.com/gpu": Devices{"GPU-1": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-1"}, Index: "1"}}}
	require.NoError(t, devices.removeUnavailableParents(nil))
	require.Contains(t, devices, spec.ResourceName("nvidia.com/gpu"))
	require.NoError(t, devices.removeUnavailableParents(map[int]struct{}{1: {}}))
	require.Empty(t, devices)
}
