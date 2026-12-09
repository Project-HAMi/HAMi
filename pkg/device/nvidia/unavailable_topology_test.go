/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */
package nvidia

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	mock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"
)

func TestUnavailableTopologySkipsUnavailableGPU(t *testing.T) {
	gpu := &mock.Device{
		GetNameFunc:    func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
		GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
		GetUUIDFunc:    func() (string, nvml.Return) { return "GPU-healthy", nvml.SUCCESS },
		GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS },
	}
	lib := &mock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return gpu, nvml.SUCCESS
		},
	}
	scores, asymmetric, err := CalculateGPUScoreWithNVML(lib, []string{"GPU-healthy"})
	require.NoError(t, err)
	require.False(t, asymmetric)
	require.Len(t, scores, 1)
	require.Equal(t, "GPU-healthy", scores[0].UUID)
}

func TestUnavailableTopologyPreservesPhysicalLinkIndices(t *testing.T) {
	makeGPU := func(uuid string) nvml.Device {
		return &mock.Device{
			GetNameFunc:                   func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
			GetMigModeFunc:                func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
			GetUUIDFunc:                   func() (string, nvml.Return) { return uuid, nvml.SUCCESS },
			GetPciInfoFunc:                func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS },
			GetTopologyCommonAncestorFunc: func(nvml.Device) (nvml.GpuTopologyLevel, nvml.Return) { return nvml.TOPOLOGY_MULTIPLE, nvml.SUCCESS },
			GetNvLinkStateFunc:            func(int) (nvml.EnableState, nvml.Return) { return nvml.FEATURE_DISABLED, nvml.SUCCESS },
		}
	}
	gpus := []nvml.Device{makeGPU("GPU-0"), nil, makeGPU("GPU-2")}
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 3, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 1 {
			return nil, nvml.ERROR_GPU_IS_LOST
		}
		return gpus[i], nvml.SUCCESS
	}}
	scores, asymmetric, err := CalculateGPUScoreWithNVML(lib, []string{"GPU-0", "GPU-2"})
	require.NoError(t, err)
	require.False(t, asymmetric)
	require.Len(t, scores, 2)
	require.Equal(t, 40, scores[0].Score["GPU-2"])
	require.Equal(t, 40, scores[1].Score["GPU-0"])
}

func TestUnavailableTopologySkipsUnavailableMIGMode(t *testing.T) {
	healthy := &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetUUIDFunc: func() (string, nvml.Return) { return "GPU-healthy", nvml.SUCCESS }, GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }, GetTopologyCommonAncestorFunc: func(nvml.Device) (nvml.GpuTopologyLevel, nvml.Return) { return 0, nvml.ERROR_GPU_IS_LOST }}
	bad := &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetUUIDFunc: func() (string, nvml.Return) { return "GPU-bad", nvml.SUCCESS }, GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_RESET_REQUIRED }, GetTopologyCommonAncestorFunc: func(nvml.Device) (nvml.GpuTopologyLevel, nvml.Return) { return 0, nvml.ERROR_GPU_IS_LOST }}
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 0 {
			return healthy, nvml.SUCCESS
		}
		return bad, nvml.SUCCESS
	}}
	scores, _, err := CalculateGPUScoreWithNVML(lib, []string{"GPU-healthy"})
	require.NoError(t, err)
	require.Len(t, scores, 1)
}

func TestUnavailableTopologyRejectsUnexpectedMIGError(t *testing.T) {
	gpu := &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NO_PERMISSION }}
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 1, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return gpu, nvml.SUCCESS }}
	_, _, err := CalculateGPUScoreWithNVML(lib, []string{"GPU-0"})
	require.ErrorIs(t, err, nvml.ERROR_NO_PERMISSION)
}
