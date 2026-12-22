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

package scheduler

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/tecorigin"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
)

func peakTestNode(vendor string, used, usedcores int64) *NodeUsage {
	return &NodeUsage{Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{{
		Device: &device.DeviceUsage{
			ID:           "dev-0",
			Count:        4,
			Used:         used,
			Totalcore:    0b1111,
			Usedcores:    usedcores,
			Totalmem:     1024,
			Type:         vendor,
			DeviceVendor: vendor,
		},
	}}}}
}

// TestPeakUsageMergesCoreMasks checks that the peak across init and app
// phases keeps every core ID for core-mask backends instead of the mask with
// the larger numeric value, and keeps the numeric max for other backends.
func TestPeakUsageMergesCoreMasks(t *testing.T) {
	prev := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = prev })
	device.DevicesMap = map[string]device.Devices{
		tecorigin.TecoDevice:      tecorigin.InitTecoDevice(tecorigin.TecoConfig{}),
		awsneuron.AWSNeuronDevice: awsneuron.InitAWSNeuronDevice(awsneuron.AWSNeuronConfig{}),
	}

	tests := []struct {
		name      string
		vendor    string
		initCores []int64
		appCores  int64
		want      int64
	}{
		{
			name:      "tecorigin keeps init-only cores",
			vendor:    tecorigin.TecoCommonWord,
			initCores: []int64{0b0111},
			appCores:  0b1000,
			want:      0b1111,
		},
		{
			name:      "tecorigin unions masks across init containers",
			vendor:    tecorigin.TecoCommonWord,
			initCores: []int64{0b0001, 0b0100},
			appCores:  0b0010,
			want:      0b0111,
		},
		{
			name:      "aws neuron keeps init-only cores",
			vendor:    awsneuron.AWSNeuronCommonWord,
			initCores: []int64{0b0011},
			appCores:  0b0100,
			want:      0b0111,
		},
		{
			name:      "count backend keeps the numeric max",
			vendor:    "NVIDIA",
			initCores: []int64{60},
			appCores:  30,
			want:      60,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := peakTestNode(tt.vendor, 0, 0)
			peak := snapshotPeakUsage(node.Devices)
			for _, cores := range tt.initCores {
				updatePeakUsage(peak, peakTestNode(tt.vendor, 1, cores))
			}
			applyPeakUsage(node, peakTestNode(tt.vendor, 1, tt.appCores), peak)
			require.Equal(t, tt.want, node.Devices.DeviceLists[0].Device.Usedcores)
		})
	}
}
