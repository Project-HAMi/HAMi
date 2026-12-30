/*
Copyright 2024 The HAMi Authors.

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

package policy

import (
	"sort"
	"testing"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/enflame"
	"github.com/Project-HAMi/HAMi/pkg/util"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestDeviceUsageListLen(t *testing.T) {
	tests := []struct {
		name     string
		list     DeviceUsageList
		expected int
	}{
		{
			name:     "empty list",
			list:     DeviceUsageList{DeviceLists: []*DeviceListsScore{}},
			expected: 0,
		},
		{
			name: "list with items",
			list: DeviceUsageList{
				DeviceLists: []*DeviceListsScore{
					{
						Device: &device.DeviceUsage{
							ID:     "device1",
							Count:  1,
							Health: true,
						},
					},
					{
						Device: &device.DeviceUsage{
							ID:     "device2",
							Count:  2,
							Health: false,
						},
					},
				},
			},
			expected: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.list.Len(); got != tt.expected {
				t.Errorf("DeviceUsageList.Len() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestSwap(t *testing.T) {
	device1 := &device.DeviceUsage{
		ID:        "device1",
		Index:     1,
		Used:      50,
		Count:     100,
		Usedmem:   512,
		Totalmem:  1024,
		Totalcore: 8,
		Usedcores: 4,
		Numa:      0,
		Type:      "GPU",
		Health:    true,
	}

	device2 := &device.DeviceUsage{
		ID:        "device2",
		Index:     2,
		Used:      75,
		Count:     150,
		Usedmem:   768,
		Totalmem:  2048,
		Totalcore: 16,
		Usedcores: 8,
		Numa:      1,
		Type:      "CPU",
		Health:    false,
	}

	dul := &DeviceUsageList{
		DeviceLists: []*DeviceListsScore{
			{Device: device1, Score: 0.5},
			{Device: device2, Score: 0.75},
		},
		Policy: "some_policy",
	}

	dul.Swap(0, 1)

	expectedResult := []*DeviceListsScore{
		{Device: device2, Score: 0.75},
		{Device: device1, Score: 0.5},
	}

	for i, dls := range dul.DeviceLists {
		if dls.Device.ID != expectedResult[i].Device.ID || dls.Score != expectedResult[i].Score {
			t.Errorf("TestSwap failed: expected %v, got %v", expectedResult, dul.DeviceLists)
			break
		}
	}
}

func TestDeviceUsageList_Less(t *testing.T) {
	tests := []struct {
		name         string
		policy       string
		numaBind     bool
		deviceLists  []*DeviceListsScore
		expectedLess bool
	}{
		{
			name:   "Binpack policy with same Numa",
			policy: "binpack",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0, Used: 10}, Score: 10},
				{Device: &device.DeviceUsage{Numa: 0, Used: 20}, Score: 20},
			},
			expectedLess: true,
		},
		{
			name:   "Binpack: score primary, lower score sorts first across NUMA",
			policy: "binpack",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 1, Used: 10}, Score: 10},
				{Device: &device.DeviceUsage{Numa: 0, Used: 20}, Score: 20},
			},
			expectedLess: true,
		},
		{
			name:   "Binpack: score primary, higher score sorts last even on lower NUMA",
			policy: "binpack",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0, Used: 10}, Score: 10},
				{Device: &device.DeviceUsage{Numa: 1, Used: 20}, Score: 20},
			},
			expectedLess: true,
		},
		{
			name:   "Binpack: NUMA tiebreaker when scores equal",
			policy: "binpack",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 15},
				{Device: &device.DeviceUsage{Numa: 1}, Score: 15},
			},
			expectedLess: true,
		},
		{
			name:   "Binpack: score primary over NUMA, high-NUMA high-score sorts last",
			policy: "binpack",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 1}, Score: 20},
				{Device: &device.DeviceUsage{Numa: 0}, Score: 10},
			},
			expectedLess: false,
		},
		{
			name:   "Spread: score primary, higher score sorts first",
			policy: "spread",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0, Used: 10}, Score: 10},
				{Device: &device.DeviceUsage{Numa: 0, Used: 20}, Score: 20},
			},
			expectedLess: false,
		},
		{
			name:   "Spread: score primary, lower score sorts last across NUMA",
			policy: "spread",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 1, Used: 10}, Score: 10},
				{Device: &device.DeviceUsage{Numa: 0, Used: 20}, Score: 20},
			},
			expectedLess: false,
		},
		{
			name:   "Spread: score primary over NUMA, high-NUMA high-score sorts first",
			policy: "spread",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 1}, Score: 20},
				{Device: &device.DeviceUsage{Numa: 0}, Score: 10},
			},
			expectedLess: true,
		},
		{
			name:   "Spread: NUMA tiebreaker when scores equal",
			policy: "spread",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 15},
				{Device: &device.DeviceUsage{Numa: 1}, Score: 15},
			},
			expectedLess: true,
		},
		// NumaBind=true: NUMA is primary, Score orders within a NUMA node.
		{
			name:     "Binpack+NumaBind: NUMA primary, higher NUMA sorts first regardless of Score",
			policy:   "binpack",
			numaBind: true,
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 1}, Score: 5},
				{Device: &device.DeviceUsage{Numa: 0}, Score: 99},
			},
			expectedLess: true,
		},
		{
			name:     "Binpack+NumaBind: same NUMA falls back to lower Score first",
			policy:   "binpack",
			numaBind: true,
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 10},
				{Device: &device.DeviceUsage{Numa: 0}, Score: 20},
			},
			expectedLess: true,
		},
		{
			name:     "Spread+NumaBind: NUMA primary, lower NUMA sorts first regardless of Score",
			policy:   "spread",
			numaBind: true,
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 5},
				{Device: &device.DeviceUsage{Numa: 1}, Score: 99},
			},
			expectedLess: true,
		},
		{
			name:     "Spread+NumaBind: same NUMA falls back to higher Score first",
			policy:   "spread",
			numaBind: true,
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 20},
				{Device: &device.DeviceUsage{Numa: 0}, Score: 10},
			},
			expectedLess: true,
		},
		{
			name:   "Mutex: busy GPU sorts before idle GPU",
			policy: "mutex",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Used: 2, Numa: 0}},
				{Device: &device.DeviceUsage{Used: 0, Numa: 0}},
			},
			expectedLess: true,
		},
		{
			name:   "Mutex: idle GPU sorts after busy GPU",
			policy: "mutex",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Used: 0, Numa: 0}},
				{Device: &device.DeviceUsage{Used: 1, Numa: 0}},
			},
			expectedLess: false,
		},
		{
			name:   "Mutex: NUMA tiebreaker when both idle",
			policy: "mutex",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Used: 0, Numa: 0}},
				{Device: &device.DeviceUsage{Used: 0, Numa: 1}},
			},
			expectedLess: true,
		},
		{
			name:   "Bare numa: NUMA is the sort key regardless of score",
			policy: "numa",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 99},
				{Device: &device.DeviceUsage{Numa: 1}, Score: 5},
			},
			expectedLess: true,
		},
		{
			name:   "Bare numa: same NUMA falls to deterministic Index tiebreak",
			policy: "numa",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Index: 3, Numa: 0}, Score: 10},
				{Device: &device.DeviceUsage{Index: 1, Numa: 0}, Score: 20},
			},
			expectedLess: false,
		},
		{
			name:   "Chain binpack,numa: score primary, numa tiebreak when scores equal",
			policy: "binpack,numa",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 15},
				{Device: &device.DeviceUsage{Numa: 1}, Score: 15},
			},
			expectedLess: true,
		},
		{
			name:   "Chain spread,numa: score primary, numa tiebreak when scores equal",
			policy: "spread,numa",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 15},
				{Device: &device.DeviceUsage{Numa: 1}, Score: 15},
			},
			expectedLess: true,
		},
		{
			name:   "Chain numa,spread: numa primary regardless of score",
			policy: "numa,spread",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 1}, Score: 5},
				{Device: &device.DeviceUsage{Numa: 0}, Score: 99},
			},
			expectedLess: false,
		},
		{
			name:   "Chain numa,spread: same NUMA falls back to spread (higher score first)",
			policy: "numa,spread",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 20},
				{Device: &device.DeviceUsage{Numa: 0}, Score: 10},
			},
			expectedLess: true,
		},
		{
			name:   "Chain mutex,spread: mutex is a Fit() filter, not a sort key; spread decides order",
			policy: "mutex,spread",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Used: 5}, Score: 10},
				{Device: &device.DeviceUsage{Used: 0}, Score: 20},
			},
			expectedLess: false,
		},
		{
			name:   "Chain with only filter tokens (mutex,topology-aware) falls back to spread",
			policy: "mutex,topology-aware",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 10},
				{Device: &device.DeviceUsage{Numa: 0}, Score: 20},
			},
			expectedLess: false,
		},
		{
			name:   "Chain binpack,numa: deterministic Index tiebreak when score and numa both tie",
			policy: "binpack,numa",
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Index: 5, Numa: 0}, Score: 10},
				{Device: &device.DeviceUsage{Index: 2, Numa: 0}, Score: 10},
			},
			expectedLess: false,
		},
		{
			name:     "Chain binpack,spread + NumaBind: numa forced primary to keep groups contiguous",
			policy:   "binpack,spread",
			numaBind: true,
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 99},
				{Device: &device.DeviceUsage{Numa: 1}, Score: 5},
			},
			expectedLess: true,
		},
		{
			name:     "Chain spread,numa + NumaBind: numa moved to front, spread breaks same-NUMA ties",
			policy:   "spread,numa",
			numaBind: true,
			deviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{Numa: 0}, Score: 20},
				{Device: &device.DeviceUsage{Numa: 0}, Score: 10},
			},
			expectedLess: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := DeviceUsageList{
				Policy:      tt.policy,
				NumaBind:    tt.numaBind,
				DeviceLists: tt.deviceLists,
			}
			i, j := 0, 1
			result := l.Less(i, j)
			if result != tt.expectedLess {
				t.Errorf("Expected %v, got %v", tt.expectedLess, result)
			}
		})
	}
}

func TestDeviceUsageListDeepCopy(t *testing.T) {
	tests := []struct {
		name     string
		original DeviceUsageList
	}{
		{
			name:     "empty",
			original: DeviceUsageList{},
		},
		{
			name: "fully populated",
			original: DeviceUsageList{
				Policy: "binpack",
				DeviceLists: []*DeviceListsScore{
					{
						Device: &device.DeviceUsage{
							ID:     "GPU-0",
							Type:   "NVIDIA",
							Health: true,
						},
						Score: 1.0,
					},
					{
						Device: &device.DeviceUsage{
							ID:     "GPU-1",
							Type:   "NVIDIA",
							Health: false,
						},
						Score: 2.0,
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			copy := tt.original.DeepCopy()

			// 1. Copy must be deeply equal to original.
			assert.DeepEqual(t, tt.original, copy)

			// 2. Mutating the copy must not affect the original.
			originalPolicy := tt.original.Policy
			copy.Policy = "spread"
			assert.Equal(t, tt.original.Policy, originalPolicy)
			if len(copy.DeviceLists) > 0 {
				originalScore := tt.original.DeviceLists[0].Score
				originalDeviceID := tt.original.DeviceLists[0].Device.ID
				copy.DeviceLists[0].Score = 99.9
				copy.DeviceLists[0].Device.ID = "mutated-gpu"
				assert.Equal(t, tt.original.DeviceLists[0].Score, originalScore)
				assert.Equal(t, tt.original.DeviceLists[0].Device.ID, originalDeviceID)
			}
		})
	}
}

func TestDeviceListsScoreDeepCopy(t *testing.T) {
	tests := []struct {
		name     string
		original *DeviceListsScore
	}{
		{
			name:     "nil",
			original: nil,
		},
		{
			name: "fully populated",
			original: &DeviceListsScore{
				Device: &device.DeviceUsage{
					ID:     "GPU-0",
					Type:   "NVIDIA",
					Health: true,
				},
				Score: 3.5,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			copy := tt.original.DeepCopy()

			if tt.original == nil {
				if copy != nil {
					t.Fatalf("expected nil, got %v", copy)
				}
				return
			}

			// 1. Copy must be deeply equal to original.
			assert.DeepEqual(t, tt.original, copy)

			// 2. Mutating the copy must not affect the original.
			copy.Score = 99.9
			copy.Device.ID = "mutated-gpu"

			assert.Equal(t, tt.original.Score, float32(3.5))
			assert.Equal(t, tt.original.Device.ID, "GPU-0")
		})
	}
}

func TestComputeScore(t *testing.T) {
	tests := []struct {
		name          string
		device        *device.DeviceUsage
		requests      device.ContainerDeviceRequests
		expectedScore float32
	}{
		{
			name: "Zero capacity device returns score 0 without panic",
			device: &device.DeviceUsage{
				ID:           "test-device",
				Type:         "type1",
				DeviceVendor: "type1",
				Count:        0,
				Totalcore:    0,
				Totalmem:     0,
			},
			requests:      make(device.ContainerDeviceRequests),
			expectedScore: 0,
		},
		{
			name: "Partial zero capacity (Count=0) returns score 0 without panic",
			device: &device.DeviceUsage{
				ID:           "test-device",
				Type:         "type1",
				DeviceVendor: "type1",
				Count:        0,
				Totalcore:    8,
				Totalmem:     4096,
			},
			requests:      make(device.ContainerDeviceRequests),
			expectedScore: 0,
		},
		{
			name: "ContainerDeviceRequests has no data",
			device: &device.DeviceUsage{
				ID:           "test-device",
				Type:         "type1",
				DeviceVendor: "type1",
				Totalcore:    4,
				Totalmem:     8192,
				Count:        10,
				Used:         2,
				Usedcores:    1,
				Usedmem:      2048,
			},
			requests:      make(device.ContainerDeviceRequests),
			expectedScore: 7.0,
		},
		{
			name: "Filter other device types and ignore Nums for slots",
			device: &device.DeviceUsage{
				ID:           "test-device",
				Type:         "type1",
				DeviceVendor: "type1",
				Totalcore:    4,
				Totalmem:     8192,
				Count:        10,
				Used:         2,
				Usedcores:    1,
				Usedmem:      2048,
			},
			requests: device.ContainerDeviceRequests{
				"type1": {
					Nums:             4,
					Type:             "type1",
					Memreq:           1024,
					MemPercentagereq: 0,
					Coresreq:         1,
				},
				"type2": {
					Nums:             2,
					Type:             "type2",
					Memreq:           4096,
					MemPercentagereq: 50,
					Coresreq:         2,
				},
			},
			expectedScore: 11.75,
		},
		{
			name: "MemPercentagereq calculation evaluates correctly",
			device: &device.DeviceUsage{
				ID:           "test-device",
				Type:         "type1",
				DeviceVendor: "type1",
				Totalcore:    10,
				Totalmem:     10000,
				Count:        10,
				Used:         0,
				Usedcores:    0,
				Usedmem:      0,
			},
			requests: device.ContainerDeviceRequests{
				"type1": {
					Nums:             1,
					Type:             "type1",
					Memreq:           0,
					MemPercentagereq: 50,
					Coresreq:         2,
				},
			},
			expectedScore: 8.0,
		},
		{
			name: "Filter other device types and aggregate same device types",
			device: &device.DeviceUsage{
				ID:           "test-device",
				Type:         "type1",
				DeviceVendor: "type1",
				Totalcore:    10,
				Totalmem:     10000,
				Count:        10,
				Used:         0,
				Usedcores:    0,
				Usedmem:      0,
			},
			requests: device.ContainerDeviceRequests{
				"container1": {
					Nums:             1,
					Type:             "type1", // Matches device type
					Memreq:           0,
					MemPercentagereq: 10,
					Coresreq:         1,
				},
				"container2": {
					Nums:             1,
					Type:             "type1", // Matches device type again
					Memreq:           0,
					MemPercentagereq: 20,
					Coresreq:         2,
				},
				"container3": {
					Nums:             1,
					Type:             "type2", // Different type, will be ignored
					Memreq:           1000,
					MemPercentagereq: 50,
					Coresreq:         5,
				},
			},
			expectedScore: 8.0,
		},
		{
			// Both gpumem and gpumem-percentage are set. Fit sizes the allocation
			// from Memreq and only falls back to the percentage when Memreq is
			// unset, so scoring has to resolve it in the same order: an 80GB card
			// booked at 20000MB must not be scored as if it were handing out 10%
			// (8192MB) of its memory.
			name: "Memreq takes precedence over MemPercentagereq when both are set",
			device: &device.DeviceUsage{
				ID:           "gpu-0",
				Type:         "NVIDIA A100-SXM4-80GB",
				DeviceVendor: "NVIDIA",
				Totalcore:    100,
				Totalmem:     81920,
				Count:        8,
				Used:         0,
				Usedcores:    0,
				Usedmem:      0,
			},
			requests: device.ContainerDeviceRequests{
				"container1": {
					Nums:             1,
					Type:             "NVIDIA",
					Memreq:           20000,
					MemPercentagereq: 10,
					Coresreq:         0,
				},
			},
			// slot 1/8 + core 0/100 + mem 20000/81920, weights 1/1/1, times util.Weight (10).
			expectedScore: 3.69140625,
		},
		{
			// Enflame sends a negative mode code (-1, request by spec) in
			// MemPercentagereq. A pod that asks only for cores has Memreq 0, and the
			// code must not be read as a percentage: -1% of a 32GB card would be
			// counted as -327MB. It scores the same as an unset (101) request.
			name: "Negative MemPercentagereq mode code counts no memory",
			device: &device.DeviceUsage{
				ID:           "gcu-0",
				Type:         "Enflame",
				DeviceVendor: "Enflame",
				Totalcore:    100,
				Totalmem:     32768,
				Count:        8,
				Used:         0,
				Usedcores:    0,
				Usedmem:      0,
			},
			requests: device.ContainerDeviceRequests{
				"container1": {
					Nums:             1,
					Type:             "Enflame",
					Memreq:           0,
					MemPercentagereq: -1,
					Coresreq:         50,
				},
			},
			// slot 1/8 + core 50/100 + mem 0, weights 1/1/1, times util.Weight (10).
			expectedScore: 6.25,
		},
		{
			// The NVIDIA device plugin registers the card's model name as the
			// device type, while the request carries the "NVIDIA" common word.
			name: "Model named device type still counts the request",
			device: &device.DeviceUsage{
				ID:           "gpu-0",
				Type:         "NVIDIA A100-SXM4-40GB",
				DeviceVendor: "NVIDIA",
				Totalcore:    100,
				Totalmem:     40960,
				Count:        10,
			},
			requests: device.ContainerDeviceRequests{
				"NVIDIA": {
					Nums:             1,
					Type:             "NVIDIA",
					Memreq:           20480,
					MemPercentagereq: 101,
					Coresreq:         30,
				},
			},
			// slots 1/10 + cores 30/100 + memory 20480/40960
			expectedScore: float32(util.Weight) * 0.9,
		},
		{
			// Cambricon takes the device type off the node's Model label.
			name: "Model named device type still counts the request for cambricon",
			device: &device.DeviceUsage{
				ID:           "mlu-0",
				Type:         "MLU370-X8",
				DeviceVendor: "MLU",
				Totalcore:    100,
				Totalmem:     40960,
				Count:        10,
			},
			requests: device.ContainerDeviceRequests{
				"MLU": {
					Nums:             1,
					Type:             "MLU",
					Memreq:           20480,
					MemPercentagereq: 101,
					Coresreq:         30,
				},
			},
			// slots 1/10 + cores 30/100 + memory 20480/40960
			expectedScore: float32(util.Weight) * 0.9,
		},
		{
			name: "Request of another vendor is not scored",
			device: &device.DeviceUsage{
				ID:           "gpu-0",
				Type:         "NVIDIA A100-SXM4-40GB",
				DeviceVendor: "NVIDIA",
				Totalcore:    100,
				Totalmem:     40960,
				Count:        10,
			},
			requests: device.ContainerDeviceRequests{
				"MLU": {
					Nums:             1,
					Type:             "MLU",
					Memreq:           20480,
					MemPercentagereq: 101,
					Coresreq:         30,
				},
			},
			expectedScore: 0,
		},
		{
			// The chart ships both "Ascend910B4" and "Ascend910B4-1" as Ascend
			// common words, so a device must only be scored against requests
			// carrying its own vendor, never one whose name contains it.
			name: "Vendors sharing a prefix are not mixed on the longer vendor",
			device: &device.DeviceUsage{
				ID:           "npu-0",
				Type:         "Ascend910B4-1",
				DeviceVendor: "Ascend910B4-1",
				Totalcore:    100,
				Totalmem:     40960,
				Count:        10,
			},
			requests: device.ContainerDeviceRequests{
				"Ascend910B4": {
					Nums:             1,
					Type:             "Ascend910B4",
					Memreq:           8192,
					MemPercentagereq: 101,
					Coresreq:         10,
				},
				"Ascend910B4-1": {
					Nums:             1,
					Type:             "Ascend910B4-1",
					Memreq:           4096,
					MemPercentagereq: 101,
					Coresreq:         20,
				},
			},
			// slots 1/10 + cores 20/100 + memory 4096/40960
			expectedScore: float32(util.Weight) * 0.4,
		},
		{
			name: "Vendors sharing a prefix are not mixed on the shorter vendor",
			device: &device.DeviceUsage{
				ID:           "npu-1",
				Type:         "Ascend910B4",
				DeviceVendor: "Ascend910B4",
				Totalcore:    100,
				Totalmem:     40960,
				Count:        10,
			},
			requests: device.ContainerDeviceRequests{
				"Ascend910B4": {
					Nums:             1,
					Type:             "Ascend910B4",
					Memreq:           8192,
					MemPercentagereq: 101,
					Coresreq:         10,
				},
				"Ascend910B4-1": {
					Nums:             1,
					Type:             "Ascend910B4-1",
					Memreq:           4096,
					MemPercentagereq: 101,
					Coresreq:         20,
				},
			},
			// slots 1/10 + cores 10/100 + memory 8192/40960
			expectedScore: float32(util.Weight) * 0.4,
		},
		{
			name: "Requests of one vendor accumulate on a model named device",
			device: &device.DeviceUsage{
				ID:           "gpu-0",
				Type:         "NVIDIA A100-SXM4-40GB",
				DeviceVendor: "NVIDIA",
				Totalcore:    100,
				Totalmem:     40960,
				Count:        10,
			},
			requests: device.ContainerDeviceRequests{
				"container1": {
					Nums:             1,
					Type:             "NVIDIA",
					Memreq:           4096,
					MemPercentagereq: 101,
					Coresreq:         10,
				},
				"container2": {
					Nums:             1,
					Type:             "NVIDIA",
					Memreq:           8192,
					MemPercentagereq: 101,
					Coresreq:         20,
				},
			},
			// slots 2/10 + cores 30/100 + memory 12288/40960
			expectedScore: float32(util.Weight) * 0.8,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := &DeviceListsScore{
				Device: tt.device,
			}

			ds.ComputeScore(tt.requests, util.DefaultDeviceScoringWeights())

			if ds.Score != tt.expectedScore {
				t.Errorf("ComputeScore() = %v, want %v", ds.Score, tt.expectedScore)
			}
		})
	}
}

func TestComputeScoreWithResourceWeights(t *testing.T) {
	requests := device.ContainerDeviceRequests{
		"request": {
			Nums:             1,
			Type:             "type1",
			MemPercentagereq: 40,
			Coresreq:         0,
		},
	}
	newDeviceScore := func(id string, used, usedCores, usedMemory int64) *DeviceListsScore {
		return &DeviceListsScore{Device: &device.DeviceUsage{
			ID: id, Type: "type1", DeviceVendor: "type1", Count: 10, Totalcore: 100, Totalmem: 100,
			Used: used, Usedcores: usedCores, Usedmem: usedMemory,
		}}
	}

	t.Run("default weights preserve current score", func(t *testing.T) {
		gpuA := newDeviceScore("gpu-a", 1, 90, 10)
		gpuB := newDeviceScore("gpu-b", 7, 10, 20)

		gpuA.ComputeScore(requests, util.DefaultDeviceScoringWeights())
		gpuB.ComputeScore(requests, util.DefaultDeviceScoringWeights())

		assert.Equal(t, gpuA.Score, float32(16))
		assert.Equal(t, gpuB.Score, float32(15))
	})

	t.Run("memory weight changes the device preference", func(t *testing.T) {
		gpuA := newDeviceScore("gpu-a", 1, 90, 10)
		gpuB := newDeviceScore("gpu-b", 7, 10, 20)
		weights := util.DeviceScoringWeights{Slot: 1, Core: 1, Memory: 3}

		gpuA.ComputeScore(requests, weights)
		gpuB.ComputeScore(requests, weights)

		assert.Equal(t, gpuA.Score, float32(26))
		assert.Equal(t, gpuB.Score, float32(27))

		binpack := DeviceUsageList{Policy: util.GPUSchedulerPolicyBinpack.String(), DeviceLists: []*DeviceListsScore{gpuA, gpuB}}
		sort.Sort(binpack)
		assert.Equal(t, binpack.DeviceLists[len(binpack.DeviceLists)-1].Device.ID, "gpu-b")

		spread := DeviceUsageList{Policy: util.GPUSchedulerPolicySpread.String(), DeviceLists: []*DeviceListsScore{gpuA, gpuB}}
		sort.Sort(spread)
		assert.Equal(t, spread.DeviceLists[len(spread.DeviceLists)-1].Device.ID, "gpu-a")
	})

	t.Run("core weight can independently change the device preference", func(t *testing.T) {
		gpuA := newDeviceScore("gpu-a", 1, 90, 10)
		gpuB := newDeviceScore("gpu-b", 7, 10, 20)
		weights := util.DeviceScoringWeights{Slot: 1, Core: 3, Memory: 1}

		gpuA.ComputeScore(requests, weights)
		gpuB.ComputeScore(requests, weights)

		assert.Equal(t, gpuA.Score, float32(34))
		assert.Equal(t, gpuB.Score, float32(17))

		binpack := DeviceUsageList{Policy: util.GPUSchedulerPolicyBinpack.String(), DeviceLists: []*DeviceListsScore{gpuA, gpuB}}
		sort.Sort(binpack)
		assert.Equal(t, binpack.DeviceLists[len(binpack.DeviceLists)-1].Device.ID, "gpu-a")
	})

	t.Run("NUMA ordering remains independent from weighted score", func(t *testing.T) {
		gpuA := newDeviceScore("gpu-a", 1, 90, 10)
		gpuB := newDeviceScore("gpu-b", 7, 10, 20)
		gpuA.Device.Numa = 0
		gpuB.Device.Numa = 1
		weights := util.DeviceScoringWeights{Slot: 1, Core: 1, Memory: 3}

		gpuA.ComputeScore(requests, weights)
		gpuB.ComputeScore(requests, weights)

		devices := DeviceUsageList{
			Policy:      util.GPUSchedulerPolicyBinpack.String(),
			NumaBind:    true,
			DeviceLists: []*DeviceListsScore{gpuA, gpuB},
		}
		sort.Sort(devices)

		// Fit consumes the list from the end. NUMA remains the primary key
		// when NUMA binding is requested, even though gpu-b has a higher score.
		assert.Equal(t, devices.DeviceLists[len(devices.DeviceLists)-1].Device.ID, "gpu-a")
	})
}

// TestLessTrimsThePolicy covers a padded policy value. IsValidGPUSchedulerPolicy
// accepts one, and Policy is also assigned straight from --gpu-scheduler-policy,
// so Less has to reach the same branch it would for the trimmed form. Comparing
// the untrimmed string matched no branch and sorted as spread, inverting the
// order a binpack annotation asked for.
func TestLessTrimsThePolicy(t *testing.T) {
	newList := func(policy string) DeviceUsageList {
		return DeviceUsageList{
			Policy: policy,
			DeviceLists: []*DeviceListsScore{
				{Device: &device.DeviceUsage{ID: "low", Numa: 0}, Score: 1},
				{Device: &device.DeviceUsage{ID: "high", Numa: 0}, Score: 9},
			},
		}
	}

	for _, policy := range []string{"binpack", " binpack ", "\tbinpack\n"} {
		l := newList(policy)
		// binpack ranks the lower score first; spread does the opposite.
		assert.Equal(t, l.Less(0, 1), true, "policy %q", policy)
	}

	for _, policy := range []string{"spread", " spread "} {
		l := newList(policy)
		assert.Equal(t, l.Less(0, 1), false, "policy %q", policy)
	}

	// mutex is a whole-string branch too: it orders busy devices first.
	for _, policy := range []string{"mutex", " mutex "} {
		l := newList(policy)
		l.DeviceLists[0].Device.Used = 0
		l.DeviceLists[1].Device.Used = 3
		assert.Equal(t, l.Less(0, 1), false, "policy %q", policy)
	}
}

func TestComputeScoreAMDCoreRequest(t *testing.T) {
	registerAMDScoring(t)
	for _, tc := range []struct {
		name                   string
		memory, percent, cores int64
		want                   float32
	}{
		{name: "percentage memory is partial", percent: 50, want: 0},
		{name: "percentage memory is full", percent: 100, want: 10},
		{name: "omitted memory reserves all cores", want: 10},
		{name: "explicit memory takes precedence", memory: 100, percent: 100, want: 0},
		{name: "core percentage resolves to CUs", memory: 100, cores: 50, want: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := &device.DeviceUsage{DeviceVendor: amd.AMDDevice, Count: 10, Totalcore: 80, Totalmem: 1000}
			score := &DeviceListsScore{Device: card}
			request := device.ContainerDeviceRequest{Type: amd.AMDDevice, Memreq: tc.memory, MemPercentagereq: tc.percent, Coresreq: tc.cores}
			score.ComputeScore(device.ContainerDeviceRequests{amd.AMDDevice: request}, util.DeviceScoringWeights{Core: 1})
			assert.Equal(t, score.Score, tc.want)
		})
	}
}

func TestAMDCoreScoreSelectsMostUtilizedGPU(t *testing.T) {
	registerAMDScoring(t)
	req := device.ContainerDeviceRequest{Type: amd.AMDDevice, Nums: 1, Memreq: 100, Coresreq: 50}
	cards := []*device.DeviceUsage{
		{ID: "small", Type: amd.AMDDevice, DeviceVendor: amd.AMDDevice, Health: true, Count: 10, Used: 1, Totalmem: 10000, Totalcore: 80, Usedcores: 8},
		{ID: "large", Type: amd.AMDDevice, DeviceVendor: amd.AMDDevice, Health: true, Count: 10, Used: 1, Totalmem: 10000, Totalcore: 120, Usedcores: 24},
	}
	list := DeviceUsageList{Policy: util.GPUSchedulerPolicyBinpack.String()}
	for _, card := range cards {
		score := &DeviceListsScore{Device: card}
		score.ComputeScore(device.ContainerDeviceRequests{amd.AMDDevice: req}, util.DeviceScoringWeights{Core: 1})
		list.DeviceLists = append(list.DeviceLists, score)
	}
	sort.Sort(list)
	sorted := []*device.DeviceUsage{list.DeviceLists[0].Device, list.DeviceLists[1].Device}
	backend := amd.InitAMDGPUDevice(amd.AMDConfig{})
	ok, selected, reason := backend.Fit(sorted, req, &corev1.Pod{}, &device.NodeInfo{}, &device.PodDevices{})
	if !ok {
		t.Fatalf("Fit failed: %s", reason)
	}
	if got := selected[amd.AMDDevice][0].UUID; got != "large" {
		t.Fatalf("selected %s; want large (70%% after allocation vs small's 60%%)", got)
	}
}

func TestAMDCoreScoreMatchesBookedCUs(t *testing.T) {
	registerAMDScoring(t)
	for _, tc := range []struct {
		name string
		req  device.ContainerDeviceRequest
		want float32
	}{
		{name: "whole WGP", req: device.ContainerDeviceRequest{Type: amd.AMDDevice, Memreq: 100, Coresreq: 11}, want: 2},
		{name: "whole card", req: device.ContainerDeviceRequest{Type: amd.AMDDevice}, want: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := &device.DeviceUsage{DeviceVendor: amd.AMDDevice, Count: 10, Totalcore: 10, Totalmem: 1000, CustomInfo: map[string]any{"cuPerWGP": float64(2)}}
			score := &DeviceListsScore{Device: card}
			score.ComputeScore(device.ContainerDeviceRequests{amd.AMDDevice: tc.req}, util.DeviceScoringWeights{Core: 1})
			if score.Score != tc.want {
				t.Fatalf("score = %v, want %v", score.Score, tc.want)
			}
		})
	}
}

func registerAMDScoring(t *testing.T) {
	t.Helper()
	previous := device.DevicesMap
	oldSupport, hadSupport := device.SupportDevices[amd.AMDDevice]
	oldRequest, hadRequest := device.InRequestDevices[amd.AMDDevice]
	t.Cleanup(func() {
		device.DevicesMap = previous
		if hadSupport {
			device.SupportDevices[amd.AMDDevice] = oldSupport
		} else {
			delete(device.SupportDevices, amd.AMDDevice)
		}
		if hadRequest {
			device.InRequestDevices[amd.AMDDevice] = oldRequest
		} else {
			delete(device.InRequestDevices, amd.AMDDevice)
		}
	})
	device.DevicesMap = map[string]device.Devices{amd.AMDDevice: amd.InitAMDGPUDevice(amd.AMDConfig{})}
}

func TestAMDScoreMemoryMatchesFit(t *testing.T) {
	registerAMDScoring(t)
	backend := device.GetDevices()[amd.AMDDevice]
	for _, tc := range []struct {
		name                         string
		total, memory, percent, want int64
	}{
		{name: "absolute before percentage", total: 1000, memory: 100, percent: 80, want: 100},
		{name: "percentage", total: 1000, percent: 25, want: 250},
		{name: "percentage minimum", total: 3, percent: 1, want: 1},
		{name: "omitted memory", total: 1000, want: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := &device.DeviceUsage{ID: "gpu-0", Type: amd.AMDDevice, DeviceVendor: amd.AMDDevice, Health: true, Count: 10, Totalcore: 80, Totalmem: tc.total}
			request := device.ContainerDeviceRequest{Type: amd.AMDDevice, Nums: 1, Memreq: tc.memory, MemPercentagereq: tc.percent}
			ok, selected, reason := backend.Fit([]*device.DeviceUsage{card}, request, &corev1.Pod{}, &device.NodeInfo{}, &device.PodDevices{})
			if !ok {
				t.Fatalf("Fit failed: %s", reason)
			}
			if got := selected[amd.AMDDevice][0].Usedmem; got != tc.want {
				t.Fatalf("Fit booked %d MB, want %d", got, tc.want)
			}
			score := &DeviceListsScore{Device: card}
			score.ComputeScore(device.ContainerDeviceRequests{amd.AMDDevice: request}, util.DeviceScoringWeights{Memory: 1})
			want := float32(util.Weight) * (float32(tc.want) / float32(tc.total))
			if score.Score != want {
				t.Fatalf("memory score = %v, want %v", score.Score, want)
			}
		})
	}
}

func registerEnflameScoring(t *testing.T) {
	t.Helper()
	previous := device.DevicesMap
	oldSupport, hadSupport := device.SupportDevices[enflame.EnflameVGCUDevice]
	oldDRS, oldMem, oldCore := enflame.EnflameResourceNameDRSGCU, enflame.EnflameResourceNameGCUMemory, enflame.EnflameResourceNameGCUCore
	oldVGCU, oldVGCUPct := enflame.EnflameResourceNameVGCU, enflame.EnflameResourceNameVGCUPercentage
	t.Cleanup(func() {
		device.DevicesMap = previous
		if hadSupport {
			device.SupportDevices[enflame.EnflameVGCUDevice] = oldSupport
		} else {
			delete(device.SupportDevices, enflame.EnflameVGCUDevice)
		}
		enflame.EnflameResourceNameDRSGCU = oldDRS
		enflame.EnflameResourceNameGCUMemory = oldMem
		enflame.EnflameResourceNameGCUCore = oldCore
		enflame.EnflameResourceNameVGCU = oldVGCU
		enflame.EnflameResourceNameVGCUPercentage = oldVGCUPct
	})
	device.DevicesMap = map[string]device.Devices{
		enflame.EnflameVGCUDevice: enflame.InitEnflameDevice(enflame.EnflameConfig{}),
	}
}

func TestEnflameScoreMatchesFit(t *testing.T) {
	registerEnflameScoring(t)
	backend := device.GetDevices()[enflame.EnflameVGCUDevice]
	profiles := map[string]string{
		"1g.10gb": "p1",
		"2g.20gb": "p2",
		"3g.30gb": "p3",
		"4g.40gb": "p4",
	}
	for _, tc := range []struct {
		name   string
		limits corev1.ResourceList
		weight util.DeviceScoringWeights
		want   func(booked device.ContainerDevice) float32
	}{
		{
			name:   "drs-gcu memory score matches Fit",
			limits: corev1.ResourceList{"enflame.com/drs-gcu": resource.MustParse("3")},
			weight: util.DeviceScoringWeights{Memory: 1},
			want: func(booked device.ContainerDevice) float32 {
				return float32(util.Weight) * (float32(booked.Usedmem) / 40960.0)
			},
		},
		{
			name:   "drs-gcu core score matches Fit",
			limits: corev1.ResourceList{"enflame.com/drs-gcu": resource.MustParse("3")},
			weight: util.DeviceScoringWeights{Core: 1},
			want: func(booked device.ContainerDevice) float32 {
				return float32(util.Weight) * (float32(booked.Usedcores) / 100.0)
			},
		},
		{
			name:   "gcu-memory in GiB matches Fit",
			limits: corev1.ResourceList{"enflame.com/gcu-memory": resource.MustParse("20")},
			weight: util.DeviceScoringWeights{Memory: 1, Core: 1},
			want: func(booked device.ContainerDevice) float32 {
				return float32(util.Weight) * (float32(booked.Usedmem)/40960.0 + float32(booked.Usedcores)/100.0)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := &device.DeviceUsage{
				ID:           "gcu-0",
				Type:         enflame.EnflameVGCUDevice,
				DeviceVendor: enflame.EnflameVGCUCommonWord,
				Health:       true,
				Count:        4,
				Totalmem:     40960,
				Totalcore:    100,
				CustomInfo: map[string]any{
					"profiles": profiles,
					"maxSlice": int64(4),
				},
			}
			req, err := backend.GenerateResourceRequests(&corev1.Container{
				Name:      "main",
				Resources: corev1.ResourceRequirements{Limits: tc.limits},
			})
			assert.NilError(t, err)
			ok, selected, reason := backend.Fit([]*device.DeviceUsage{card}, req, &corev1.Pod{}, &device.NodeInfo{}, &device.PodDevices{})
			if !ok {
				t.Fatalf("Fit failed: %s", reason)
			}
			booked := selected[enflame.EnflameVGCUDevice][0]
			score := &DeviceListsScore{Device: card}
			score.ComputeScore(device.ContainerDeviceRequests{enflame.EnflameVGCUDevice: req}, tc.weight)
			if want := tc.want(booked); score.Score != want {
				t.Fatalf("score = %v, want %v (booked mem=%d cores=%d)", score.Score, want, booked.Usedmem, booked.Usedcores)
			}
		})
	}
}
