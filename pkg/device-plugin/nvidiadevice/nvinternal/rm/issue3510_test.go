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
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/nvmlutil"

	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/stretchr/testify/require"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

func TestIssue3510ReplicaSelectionSkipsOnlyKnownUnavailableIndices(t *testing.T) {
	devices := DeviceMap{"nvidia.com/gpu": Devices{
		"GPU-0": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0"}, Index: "0"},
		"GPU-2": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-2"}, Index: "2"},
	}}
	config := &spec.ReplicatedResources{Resources: []spec.ReplicatedResource{{Name: "nvidia.com/gpu", Devices: spec.ReplicatedDevices{List: []spec.ReplicatedDeviceRef{"1", "2"}}, Replicas: 2}}}
	result, err := updateDeviceMapWithReplicas(config, devices, &unavailableDevices{indices: map[int]struct{}{1: {}}})
	require.NoError(t, err)
	require.Contains(t, result["nvidia.com/gpu"], "GPU-0")
	require.Contains(t, result["nvidia.com/gpu"], string(NewAnnotatedID("GPU-2", 0)))
	require.Contains(t, result["nvidia.com/gpu"], string(NewAnnotatedID("GPU-2", 1)))
	_, err = updateDeviceMapWithReplicas(config, devices, &unavailableDevices{indices: map[int]struct{}{}})
	require.ErrorContains(t, err, "no matching device at index: 1")
	config.Resources[0].Devices.List = []spec.ReplicatedDeviceRef{"1"}
	result, err = updateDeviceMapWithReplicas(config, devices, &unavailableDevices{indices: map[int]struct{}{1: {}}})
	require.NoError(t, err)
	require.Len(t, result["nvidia.com/gpu"], 2)
	require.Contains(t, result["nvidia.com/gpu"], "GPU-0")
	require.Contains(t, result["nvidia.com/gpu"], "GPU-2")
}

type issue3510DeviceInfo struct{ id string }

func (d issue3510DeviceInfo) GetUUID() (string, error)              { return d.id, nil }
func (d issue3510DeviceInfo) GetPaths() ([]string, error)           { return []string{"/dev/nvidia"}, nil }
func (d issue3510DeviceInfo) GetNumaNode() (bool, int, error)       { return false, 0, nil }
func (d issue3510DeviceInfo) GetTotalMemory() (uint64, error)       { return 1024, nil }
func (d issue3510DeviceInfo) GetComputeCapability() (string, error) { return "8.0", nil }

func TestIssue3510BuildDeviceMapKeepsHealthyPhysicalIndices(t *testing.T) {
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 3, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 1 {
			return nil, nvml.ERROR_GPU_IS_LOST
		}
		return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}, nvml.SUCCESS
	}}
	skipped := map[int]struct{}{}
	strategy := spec.MigStrategyNone
	b := deviceMapBuilder{Interface: nvmlutil.AvailableDevices{Interface: device.New(lib, device.WithVerifySymbols(false)), NVML: lib, Skipped: skipped, CheckMIGMode: true}, migStrategy: &strategy, resources: &spec.Resources{GPUs: []spec.Resource{{Pattern: "*", Name: "nvidia.com/gpu"}}}, replicatedResources: &spec.ReplicatedResources{}, unavailable: &unavailableDevices{indices: skipped}, newGPUDevice: func(i int, _ nvml.Device) (string, deviceInfo) {
		return fmt.Sprint(i), issue3510DeviceInfo{id: fmt.Sprintf("GPU-%d", i)}
	}}
	result, err := b.build()
	require.NoError(t, err)
	require.Len(t, result["nvidia.com/gpu"], 2)
	require.Equal(t, "0", result["nvidia.com/gpu"]["GPU-0"].Index)
	require.Equal(t, "2", result["nvidia.com/gpu"]["GPU-2"].Index)
	require.Contains(t, skipped, 1)
}

type issue3510Info struct{ info.Interface }

func (issue3510Info) ResolvePlatform() info.Platform { return info.PlatformNVML }

func TestIssue3510NVMLResourceManagersDiscoverHealthyDevices(t *testing.T) {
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
	managers, err := NewNVMLResourceManagers(issue3510Info{}, lib, device.New(lib, device.WithVerifySymbols(false)), cfg)
	require.NoError(t, err)
	require.Len(t, managers, 1)
	devices := managers[0].Devices()
	require.Len(t, devices, 2)
	require.Equal(t, "0", devices["GPU-0"].Index)
	require.Equal(t, "2", devices["GPU-2"].Index)
	require.Equal(t, []string{"/dev/nvidia2"}, devices["GPU-2"].Paths)
	require.Equal(t, "Healthy", devices["GPU-2"].Health)
}

func TestIssue3510ReplicaSelectionSkipsOnlyConfirmedLostUUID(t *testing.T) {
	const lost = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const unknown = "GPU-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const healthy = "GPU-cccccccc-cccc-cccc-cccc-cccccccccccc"
	devices := DeviceMap{"nvidia.com/gpu": Devices{healthy: &Device{Device: kubeletdevicepluginv1beta1.Device{ID: healthy}, Index: "2"}}}
	config := &spec.ReplicatedResources{Resources: []spec.ReplicatedResource{{Name: "nvidia.com/gpu", Devices: spec.ReplicatedDevices{List: []spec.ReplicatedDeviceRef{lost, healthy}}, Replicas: 2}}}
	unavailable := &unavailableDevices{lostUUID: func(uuid string) bool { return uuid == lost }}
	result, err := updateDeviceMapWithReplicas(config, devices, unavailable)
	require.NoError(t, err)
	require.Contains(t, result["nvidia.com/gpu"], string(NewAnnotatedID(healthy, 0)))
	config.Resources[0].Devices.List = []spec.ReplicatedDeviceRef{unknown, healthy}
	_, err = updateDeviceMapWithReplicas(config, devices, unavailable)
	require.ErrorContains(t, err, "no matching device with UUID")
}

func TestIssue3510ResourceManagerChecksLostUUIDWithoutHidingUnknown(t *testing.T) {
	const lost = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const unknown = "GPU-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const healthy = "GPU-cccccccc-cccc-cccc-cccc-cccccccccccc"
	lib := &mock.Interface{
		InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return &mock.Device{
				GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetUUIDFunc: func() (string, nvml.Return) { return healthy, nvml.SUCCESS },
				GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }, GetMinorNumberFunc: func() (int, nvml.Return) { return 1, nvml.SUCCESS },
				GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS }, GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) { return nvml.Memory{Total: 8 << 30}, nvml.SUCCESS },
				GetCudaComputeCapabilityFunc: func() (int, int, nvml.Return) { return 8, 0, nvml.SUCCESS },
			}, nvml.SUCCESS
		},
		DeviceGetHandleByUUIDFunc: func(uuid string) (nvml.Device, nvml.Return) {
			if uuid == lost {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return nil, nvml.ERROR_NOT_FOUND
		},
	}
	strategy := spec.MigStrategyNone
	cfg := &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{MigStrategy: &strategy}}, Resources: spec.Resources{GPUs: []spec.Resource{{Pattern: "*", Name: "nvidia.com/gpu"}}}, Sharing: spec.Sharing{TimeSlicing: spec.ReplicatedResources{Resources: []spec.ReplicatedResource{{Name: "nvidia.com/gpu", Devices: spec.ReplicatedDevices{List: []spec.ReplicatedDeviceRef{lost, healthy}}, Replicas: 2}}}}}
	managers, err := NewNVMLResourceManagers(issue3510Info{}, lib, device.New(lib, device.WithVerifySymbols(false)), cfg)
	require.NoError(t, err)
	require.Len(t, managers, 1)
	require.Len(t, managers[0].Devices(), 2)
	cfg.Sharing.TimeSlicing.Resources[0].Devices.List[0] = unknown
	_, err = NewNVMLResourceManagers(issue3510Info{}, lib, device.New(lib, device.WithVerifySymbols(false)), cfg)
	require.ErrorContains(t, err, "no matching device with UUID")
}

func TestIssue3510RemovesFullAndMIGDevicesForUnavailableParent(t *testing.T) {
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

func TestIssue3510DiscoveryOmitsGPUUnavailableInLaterPass(t *testing.T) {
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
		return fmt.Sprint(i), issue3510DeviceInfo{id: fmt.Sprintf("GPU-%d", i)}
	}}
	result, err := b.build()
	require.NoError(t, err)
	require.Contains(t, result["nvidia.com/gpu"], "GPU-0")
	require.NotContains(t, result["nvidia.com/gpu"], "GPU-1")
	require.GreaterOrEqual(t, calls, 3)
}

func TestIssue3510DiscoverySkipsUnavailableMIGMode(t *testing.T) {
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
					return fmt.Sprint(i), issue3510DeviceInfo{id: fmt.Sprintf("GPU-%d", i)}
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

func TestIssue3510ReplicaRulesDoNotRestoreSelectedOriginals(t *testing.T) {
	for _, lostFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost-first-%v", lostFirst), func(t *testing.T) {
			devices := DeviceMap{"nvidia.com/gpu": Devices{
				"GPU-0": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0"}, Index: "0"},
				"GPU-2": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-2"}, Index: "2"},
			}}
			selected := spec.ReplicatedResource{Name: "nvidia.com/gpu", Devices: spec.ReplicatedDevices{List: []spec.ReplicatedDeviceRef{"0"}}, Replicas: 2}
			lost := spec.ReplicatedResource{Name: "nvidia.com/gpu", Devices: spec.ReplicatedDevices{List: []spec.ReplicatedDeviceRef{"1"}}, Replicas: 2}
			rules := []spec.ReplicatedResource{selected, lost}
			if lostFirst {
				rules[0], rules[1] = rules[1], rules[0]
			}
			result, err := updateDeviceMapWithReplicas(&spec.ReplicatedResources{Resources: rules}, devices, &unavailableDevices{indices: map[int]struct{}{1: {}}})
			require.NoError(t, err)
			require.NotContains(t, result["nvidia.com/gpu"], "GPU-0")
			require.Contains(t, result["nvidia.com/gpu"], string(NewAnnotatedID("GPU-0", 0)))
			require.Contains(t, result["nvidia.com/gpu"], string(NewAnnotatedID("GPU-0", 1)))
			require.Contains(t, result["nvidia.com/gpu"], "GPU-2")
		})
	}
}

func TestIssue3510ReplicaMultipleHealthyRulesPreserveOnlyUnselected(t *testing.T) {
	devices := DeviceMap{"nvidia.com/gpu": Devices{
		"GPU-0": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0"}, Index: "0"},
		"GPU-1": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-1"}, Index: "1"},
		"GPU-2": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-2"}, Index: "2"},
	}}
	cfg := &spec.ReplicatedResources{Resources: []spec.ReplicatedResource{
		{Name: "nvidia.com/gpu", Rename: "nvidia.com/gpu.shared", Devices: spec.ReplicatedDevices{List: []spec.ReplicatedDeviceRef{"0"}}, Replicas: 2},
		{Name: "nvidia.com/gpu", Rename: "nvidia.com/gpu.shared", Devices: spec.ReplicatedDevices{List: []spec.ReplicatedDeviceRef{"1"}}, Replicas: 2},
	}}
	result, err := updateDeviceMapWithReplicas(cfg, devices, nil)
	require.NoError(t, err)
	require.Len(t, result["nvidia.com/gpu"], 1)
	require.Contains(t, result["nvidia.com/gpu"], "GPU-2")
	require.Len(t, result["nvidia.com/gpu.shared"], 4)
}

func TestReviewReplicaUUIDResetRequired(t *testing.T) {
	const lost = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const healthy = "GPU-cccccccc-cccc-cccc-cccc-cccccccccccc"
	lib := &mock.Interface{InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS }, DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 0 {
			return nil, nvml.ERROR_RESET_REQUIRED
		}
		return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetUUIDFunc: func() (string, nvml.Return) { return healthy, nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }, GetMinorNumberFunc: func() (int, nvml.Return) { return 1, nvml.SUCCESS }, GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS }, GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) { return nvml.Memory{Total: 8 << 30}, nvml.SUCCESS }, GetCudaComputeCapabilityFunc: func() (int, int, nvml.Return) { return 8, 0, nvml.SUCCESS }}, nvml.SUCCESS
	}, DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) { return nil, nvml.ERROR_RESET_REQUIRED }}
	strategy := spec.MigStrategyNone
	cfg := &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{MigStrategy: &strategy}}, Resources: spec.Resources{GPUs: []spec.Resource{{Pattern: "*", Name: "nvidia.com/gpu"}}}, Sharing: spec.Sharing{TimeSlicing: spec.ReplicatedResources{Resources: []spec.ReplicatedResource{{Name: "nvidia.com/gpu", Devices: spec.ReplicatedDevices{List: []spec.ReplicatedDeviceRef{lost, healthy}}, Replicas: 2}}}}}
	_, err := NewNVMLResourceManagers(issue3510Info{}, lib, device.New(lib, device.WithVerifySymbols(false)), cfg)
	require.NoError(t, err)
}

func TestReviewPreferredAllocationSkipsLostGPU(t *testing.T) {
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

func TestReviewPreferredAllocationPreservesValidation(t *testing.T) {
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

func TestReviewRemovingUnavailableParentsPreservesAndPrunesResources(t *testing.T) {
	devices := DeviceMap{"nvidia.com/gpu": Devices{"GPU-1": &Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-1"}, Index: "1"}}}
	require.NoError(t, devices.removeUnavailableParents(nil))
	require.Contains(t, devices, spec.ResourceName("nvidia.com/gpu"))
	require.NoError(t, devices.removeUnavailableParents(map[int]struct{}{1: {}}))
	require.Empty(t, devices)
}
