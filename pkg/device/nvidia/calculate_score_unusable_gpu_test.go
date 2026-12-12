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

package nvidia

import (
	"fmt"
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"
)

// topologyLib returns an NVML mock with three GPUs on the same CPU, where
// GPU lost fails the handle lookup with ERROR_GPU_IS_LOST.
func topologyLib(lost int) nvml.Interface {
	devices := make([]*nvmlmock.Device, 3)
	for i := range devices {
		devices[i] = &nvmlmock.Device{
			GetNameFunc:    func() (string, nvml.Return) { return "NVIDIA A100-SXM4-80GB", nvml.SUCCESS },
			GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
			GetUUIDFunc:    func() (string, nvml.Return) { return fmt.Sprintf("GPU-%d", i), nvml.SUCCESS },
			GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) {
				return nvml.PciInfo(mockPciInfo(fmt.Sprintf("0000:%02x:00.0", i+1))), nvml.SUCCESS
			},
			GetTopologyCommonAncestorFunc: func(nvml.Device) (nvml.GpuTopologyLevel, nvml.Return) {
				return nvml.TOPOLOGY_NODE, nvml.SUCCESS
			},
			GetNvLinkStateFunc: func(int) (nvml.EnableState, nvml.Return) {
				return nvml.FEATURE_DISABLED, nvml.ERROR_NOT_SUPPORTED
			},
		}
	}
	return &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return len(devices), nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == lost {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return devices[i], nvml.SUCCESS
		},
	}
}

func TestCalculateGPUScoreSkipsUnusableGPU(t *testing.T) {
	for lost, healthy := range map[int][]string{
		0: {"GPU-1", "GPU-2"},
		1: {"GPU-0", "GPU-2"},
	} {
		t.Run(fmt.Sprintf("gpu %d lost", lost), func(t *testing.T) {
			scores, asymmetric, err := CalculateGPUScoreWithNVML(topologyLib(lost), healthy)
			require.NoError(t, err)
			require.False(t, asymmetric)
			require.Len(t, scores, 2)
			// Same CPU scores 20; 0 would mean the links were keyed by
			// the wrong index after the skipped GPU.
			require.Equal(t, map[string]int{healthy[1]: 20}, scores[0].Score)
			require.Equal(t, map[string]int{healthy[0]: 20}, scores[1].Score)
		})
	}
}

func TestCalculateGPUScoreKeepsNVMLIndex(t *testing.T) {
	lib := topologyLib(0)
	devices, err := (&deviceListBuilder{nvmllib: lib, devicelib: NewUsableDevices(lib, device.New(lib))}).buildWithSession()
	require.NoError(t, err)
	require.Len(t, devices, 2)
	require.Equal(t, 1, devices[0].Index)
	require.Equal(t, 2, devices[1].Index)
	require.Len(t, devices[0].Links[2], 1)
	require.Len(t, devices[1].Links[1], 1)
}
