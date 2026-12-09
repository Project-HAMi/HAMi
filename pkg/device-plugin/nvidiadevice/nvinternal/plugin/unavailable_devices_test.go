/*
 * Copyright (c) 2026, HAMi. All rights reserved.
 * Licensed under the Apache License, Version 2.0.
 */
package plugin

import (
	"context"
	"fmt"
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvlib/pkg/nvlib/info"
	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"
)

func TestUnavailableInventorySkipsLostDevice(t *testing.T) {
	devices := make([]*nvmlmock.Device, 4)
	for i := range devices {
		devices[i] = &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "NVIDIA A100", nvml.SUCCESS }}
	}
	m := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc:           func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:       func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return len(devices), nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 1 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return devices[i], nvml.SUCCESS
		},
	})
	require.NoError(t, m.Init())
	t.Cleanup(m.Shutdown)
	count, err := m.deviceInventory()
	require.NoError(t, err)
	require.Equal(t, 4, count)
}

func TestUnavailableInventoryFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		returns   []nvml.Return
		wantError bool
	}{
		{"healthy", []nvml.Return{nvml.SUCCESS, nvml.SUCCESS}, false},
		{"multiple unavailable", []nvml.Return{nvml.ERROR_GPU_IS_LOST, nvml.ERROR_RESET_REQUIRED, nvml.SUCCESS}, false},
		{"unknown with healthy peer", []nvml.Return{nvml.ERROR_UNKNOWN, nvml.SUCCESS}, false},
		{"all unknown", []nvml.Return{nvml.ERROR_UNKNOWN}, true},
		{"all unavailable", []nvml.Return{nvml.ERROR_GPU_IS_LOST, nvml.ERROR_RESET_REQUIRED}, true},
		{"unexpected error", []nvml.Return{nvml.SUCCESS, nvml.ERROR_NO_PERMISSION}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMigInstanceManager(&nvmlmock.Interface{
				InitFunc:           func() nvml.Return { return nvml.SUCCESS },
				ShutdownFunc:       func() nvml.Return { return nvml.SUCCESS },
				DeviceGetCountFunc: func() (int, nvml.Return) { return len(tc.returns), nvml.SUCCESS },
				DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
					if tc.returns[i] != nvml.SUCCESS {
						return nil, tc.returns[i]
					}
					return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }}, nvml.SUCCESS
				},
			})
			require.NoError(t, m.Init())
			t.Cleanup(m.Shutdown)
			_, err := m.deviceInventory()
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestUnavailableRecoverySkipsUnavailableIdleGPU(t *testing.T) {
	device := &nvmlmock.Device{GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}
	m := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return device, nvml.SUCCESS
		},
	})
	require.NoError(t, m.Init())
	t.Cleanup(m.Shutdown)
	require.NoError(t, m.RestoreAllocations(2, nil, nil, false))
	require.Error(t, m.RestoreAllocations(2, map[int]struct{}{0: {}}, nil, false))
	require.Error(t, m.RestoreAllocations(2, nil, map[string]migOwnershipRecord{"existing": {}}, false))
}

func TestUnavailableDisableMIGSkipsUnavailableBeforeMutation(t *testing.T) {
	dev := &nvmlmock.Device{GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}
	m := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return dev, nvml.SUCCESS
		},
	})
	require.NoError(t, m.Init())
	t.Cleanup(m.Shutdown)
	disabled, err := m.DisableIdleGPUs(2, nil)
	require.NoError(t, err)
	require.Equal(t, []int{1}, disabled)
}

func TestUnavailableRecoveryDoesNotSkipFailureAfterPreflight(t *testing.T) {
	calls := 0
	dev := &nvmlmock.Device{GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}
	m := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) {
			calls++
			if calls > 1 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return dev, nvml.SUCCESS
		},
	})
	require.NoError(t, m.Init())
	t.Cleanup(m.Shutdown)
	require.ErrorIs(t, m.RestoreAllocations(1, nil, nil, false), nvml.ERROR_GPU_IS_LOST)
}

func TestUnavailableRecoveryAllowsOwnershipOnAccessibleGPU(t *testing.T) {
	healthy := &nvmlmock.Device{
		GetIndexFunc:   func() (int, nvml.Return) { return 1, nvml.SUCCESS },
		GetUUIDFunc:    func() (string, nvml.Return) { return "GPU-healthy", nvml.SUCCESS },
		GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
	}
	lib := &nvmlmock.Interface{
		InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return healthy, nvml.SUCCESS
		},
		DeviceGetHandleByUUIDFunc: func(uuid string) (nvml.Device, nvml.Return) {
			if uuid == "GPU-healthy" {
				return healthy, nvml.SUCCESS
			}
			return nil, nvml.ERROR_NOT_FOUND
		},
	}
	m := newMigInstanceManager(lib)
	require.NoError(t, m.Init())
	t.Cleanup(m.Shutdown)
	owned := map[string]migOwnershipRecord{"MIG-healthy": {ParentGPUUUID: "GPU-healthy"}}
	require.NoError(t, m.RestoreAllocations(2, nil, owned, false))
	require.Contains(t, owned, "MIG-healthy")
	owned["MIG-unknown"] = migOwnershipRecord{ParentGPUUUID: "GPU-unknown"}
	require.Error(t, m.RestoreAllocations(2, nil, owned, false))
	delete(owned, "MIG-unknown")
	healthy.GetUUIDFunc = func() (string, nvml.Return) { return "GPU-mismatch", nvml.SUCCESS }
	require.Error(t, m.RestoreAllocations(2, nil, owned, false))
	healthy.GetUUIDFunc = func() (string, nvml.Return) { return "GPU-healthy", nvml.SUCCESS }
	healthy.GetIndexFunc = func() (int, nvml.Return) { return 0, nvml.SUCCESS }
	require.Error(t, m.RestoreAllocations(2, nil, owned, false))
}

type unavailableTestPlatform struct{ info.Interface }

func (unavailableTestPlatform) ResolvePlatform() info.Platform { return info.PlatformNVML }

func TestUnavailableResourceManagerFeedsHealthyRegistration(t *testing.T) {
	gpus := map[int]nvml.Device{}
	for _, index := range []int{0, 2} {
		i := index
		gpus[i] = &nvmlmock.Device{
			GetNameFunc:                  func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
			GetUUIDFunc:                  func() (string, nvml.Return) { return fmt.Sprintf("GPU-%d", i), nvml.SUCCESS },
			GetIndexFunc:                 func() (int, nvml.Return) { return i, nvml.SUCCESS },
			GetMigModeFunc:               func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
			GetMinorNumberFunc:           func() (int, nvml.Return) { return i, nvml.SUCCESS },
			GetPciInfoFunc:               func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS },
			GetMemoryInfoFunc:            func() (nvml.Memory, nvml.Return) { return nvml.Memory{Total: 8 << 30}, nvml.SUCCESS },
			GetCudaComputeCapabilityFunc: func() (int, int, nvml.Return) { return 8, 0, nvml.SUCCESS },
		}
	}
	lib := &nvmlmock.Interface{
		InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return 3, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if d, ok := gpus[i]; ok {
				return d, nvml.SUCCESS
			}
			return nil, nvml.ERROR_GPU_IS_LOST
		},
		DeviceGetHandleByUUIDFunc: func(uuid string) (nvml.Device, nvml.Return) {
			switch uuid {
			case "GPU-0":
				return gpus[0], nvml.SUCCESS
			case "GPU-2":
				return gpus[2], nvml.SUCCESS
			default:
				return nil, nvml.ERROR_NOT_FOUND
			}
		},
	}
	strategy := spec.MigStrategyNone
	cfg := &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{MigStrategy: &strategy}}, Resources: spec.Resources{GPUs: []spec.Resource{{Pattern: "*", Name: "nvidia.com/gpu"}}}}
	managers, err := rm.NewNVMLResourceManagers(unavailableTestPlatform{}, lib, device.New(lib, device.WithVerifySymbols(false)), cfg)
	require.NoError(t, err)
	require.Len(t, managers, 1)
	manager := newMigInstanceManager(lib)
	require.NoError(t, manager.Init())
	t.Cleanup(manager.Shutdown)
	plugin := &NvidiaDevicePlugin{rm: managers[0], migMgr: manager}
	devices, err := plugin.getAPIDevices()
	require.NoError(t, err)
	require.Len(t, *devices, 2)
	seen := map[string]uint{}
	for _, d := range *devices {
		require.True(t, d.Health)
		seen[d.ID] = d.Index
	}
	require.Equal(t, map[string]uint{"GPU-0": 0, "GPU-2": 2}, seen)

	previousClient, previousNode := client.KubeClient, util.NodeName
	t.Cleanup(func() { client.KubeClient, util.NodeName = previousClient, previousNode })
	util.NodeName = "unavailableTest-node"
	client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: util.NodeName}})
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "false")
	changed, err := plugin.RegisterInAnnotation()
	require.NoError(t, err)
	require.True(t, changed)
	node, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
	require.NoError(t, err)
	annotation := node.Annotations[nvidia.RegisterAnnos]
	require.Contains(t, annotation, "GPU-0")
	require.Contains(t, annotation, "GPU-2")
	require.NotContains(t, annotation, "GPU-1")
}

func TestUnavailableMIGRecoveryAndDisableSkipUnavailableModeBeforeMutation(t *testing.T) {
	for _, status := range []nvml.Return{nvml.ERROR_GPU_IS_LOST, nvml.ERROR_RESET_REQUIRED, nvml.ERROR_UNKNOWN} {
		t.Run(status.Error(), func(t *testing.T) {
			broken := &nvmlmock.Device{GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, status }}
			healthy := &nvmlmock.Device{GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}
			m := newMigInstanceManager(&nvmlmock.Interface{
				InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
				DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
					if i == 0 {
						return broken, nvml.SUCCESS
					}
					return healthy, nvml.SUCCESS
				},
			})
			require.NoError(t, m.Init())
			t.Cleanup(m.Shutdown)
			require.NoError(t, m.RestoreAllocations(2, nil, nil, false))
			needsDisable, err := m.needsMigDisable(2)
			require.NoError(t, err)
			require.False(t, needsDisable)
			disabled, err := m.DisableIdleGPUs(2, nil)
			require.NoError(t, err)
			require.Equal(t, []int{1}, disabled)
			require.Error(t, m.RestoreAllocations(2, map[int]struct{}{0: {}}, nil, false))
			_, err = m.DisableIdleGPUs(2, map[int]struct{}{0: {}})
			require.Error(t, err)
			require.Error(t, m.RestoreAllocations(2, nil, map[string]migOwnershipRecord{"unknown": {}}, false))
		})
	}
}

func TestUnavailableInventorySkipsDeviceLostAfterHandleAcquisition(t *testing.T) {
	m := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc: func() nvml.Return { return nvml.SUCCESS }, ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) {
				if i == 0 {
					return "", nvml.ERROR_GPU_IS_LOST
				}
				return "healthy", nvml.SUCCESS
			}}, nvml.SUCCESS
		},
	})
	require.NoError(t, m.Init())
	t.Cleanup(m.Shutdown)
	count, err := m.deviceInventory()
	require.NoError(t, err)
	require.Equal(t, 2, count)
}
