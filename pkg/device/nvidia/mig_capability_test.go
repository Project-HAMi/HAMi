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
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

func a100MigProfiles() []device.MigProfile {
	return []device.MigProfile{
		{Name: "1g.5gb", MemoryMB: 5120, Core: 14, SliceCount: 1, InstanceCount: 7, Placements: []device.MigPlacement{{Start: 0, Size: 1}, {Start: 1, Size: 1}, {Start: 2, Size: 1}, {Start: 3, Size: 1}, {Start: 4, Size: 1}, {Start: 5, Size: 1}, {Start: 6, Size: 1}}},
		{Name: "2g.10gb", MemoryMB: 10240, Core: 28, SliceCount: 2, InstanceCount: 3, Placements: []device.MigPlacement{{Start: 0, Size: 2}, {Start: 2, Size: 2}, {Start: 4, Size: 2}}},
		{Name: "3g.20gb", MemoryMB: 20480, Core: 42, SliceCount: 3, InstanceCount: 2, Placements: []device.MigPlacement{{Start: 0, Size: 4}, {Start: 4, Size: 4}}},
	}
}

func TestAddResourceUsageUsesReportedProfileAndPlacement(t *testing.T) {
	dev := &NvidiaGPUDevices{}
	usage := &device.DeviceUsage{ID: "GPU-a", Mode: MigMode, MigProfiles: a100MigProfiles()}
	ctr := &device.ContainerDevice{UUID: "GPU-a", Usedmem: 10000}
	if err := dev.AddResourceUsage(nil, usage, ctr); err != nil {
		t.Fatalf("allocate MIG capability: %v", err)
	}
	if ctr.UUID != "GPU-a" {
		t.Fatalf("physical UUID was rewritten: %s", ctr.UUID)
	}
	if ctr.Usedmem != 10240 || ctr.Usedcores != 28 {
		t.Fatalf("allocated resources=(%d,%d), want reported 2g metadata", ctr.Usedmem, ctr.Usedcores)
	}
	if ctr.CustomInfo[MigProfileCustomInfo] != "2g.10gb" || ctr.CustomInfo[MigPlacementCustomInfo] != (device.MigPlacement{Start: 0, Size: 2}) {
		t.Fatalf("unexpected scheduler reservation: %+v", ctr.CustomInfo)
	}
}

func TestCustomFilterUsesReportedPlacementCapacity(t *testing.T) {
	dev := &NvidiaGPUDevices{}
	usage := &device.DeviceUsage{
		Mode: MigMode, MigProfiles: a100MigProfiles(),
		MigAllocationsInUse: []device.MigAllocation{
			{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 0, Size: 2}},
			{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 2, Size: 2}},
			{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 4, Size: 2}},
		},
	}
	if dev.CustomFilterRule(nil, device.ContainerDeviceRequest{Memreq: 10000}, nil, usage, nil) {
		t.Fatal("fourth 2g request should not fit reported placements")
	}
	if !dev.CustomFilterRule(nil, device.ContainerDeviceRequest{Memreq: 5000}, nil, usage, nil) {
		t.Fatal("1g request should fit the remaining placement")
	}
}

func TestCustomFilterIgnoresQueuedAllocationsForOtherGPUs(t *testing.T) {
	dev := &NvidiaGPUDevices{}
	usage := &device.DeviceUsage{
		ID: "GPU-a", Mode: MigMode, MigProfiles: a100MigProfiles(),
		MigAllocationsInUse: []device.MigAllocation{
			{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 0, Size: 2}},
			{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 2, Size: 2}},
			{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 4, Size: 2}},
		},
	}
	queued := device.ContainerDevices{{UUID: "GPU-b", Usedmem: 5000}}
	if !dev.CustomFilterRule(nil, device.ContainerDeviceRequest{Memreq: 5000}, queued, usage, nil) {
		t.Fatal("allocation queued on another GPU consumed this GPU's remaining placement")
	}
	queued[0].UUID = "GPU-a"
	if dev.CustomFilterRule(nil, device.ContainerDeviceRequest{Memreq: 5000}, queued, usage, nil) {
		t.Fatal("two allocations on this GPU should not fit its single remaining placement")
	}
}

func TestFitUsesEffectivePercentageMemoryForMigPlacement(t *testing.T) {
	dev := InitNvidiaDevice(NvidiaConfig{})
	usage := &device.DeviceUsage{
		ID: "GPU-a", Type: NvidiaGPUDevice, Mode: MigMode, Health: true,
		Count: 7, Used: 3, Totalmem: 40960, Usedmem: 30720, Totalcore: 100,
		MigProfiles: a100MigProfiles(),
		MigAllocationsInUse: []device.MigAllocation{
			{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 0, Size: 2}},
			{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 2, Size: 2}},
			{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 4, Size: 2}},
		},
	}
	request := device.ContainerDeviceRequest{
		Nums: 1, Type: NvidiaGPUDevice, MemPercentagereq: 25,
	}
	fit, _, _ := dev.Fit([]*device.DeviceUsage{usage}, request, &corev1.Pod{}, &device.NodeInfo{}, &device.PodDevices{})
	if fit {
		t.Fatal("25 percent memory request should not fit when only a 1g placement remains")
	}
}

func TestFitIgnoresCoreRequestWhenMigPlacementIsFree(t *testing.T) {
	// Real cards report 1/7 of the SMs rounded up, so seven 1g slices add up to 105.
	profiles := a100MigProfiles()
	profiles[0].Core = 15
	tests := []struct {
		name       string
		slicesUsed int
		coresreq   int64
		want       bool
	}{
		{name: "no core request", slicesUsed: 3, coresreq: 0, want: true},
		{name: "more cores than the card has left", slicesUsed: 3, coresreq: 60, want: true},
		{name: "all cores on a shared card", slicesUsed: 1, coresreq: 100, want: true},
		{name: "last slice", slicesUsed: 6, coresreq: 15, want: true},
		{name: "no slice left", slicesUsed: 7, coresreq: 15, want: false},
		{name: "out of range", slicesUsed: 0, coresreq: 101, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := InitNvidiaDevice(NvidiaConfig{})
			usage := &device.DeviceUsage{
				ID: "GPU-a", Type: NvidiaGPUDevice, Mode: MigMode, Health: true,
				Count: 10, Used: int64(tt.slicesUsed), Totalmem: 40960, Usedmem: int64(tt.slicesUsed) * 5120,
				Totalcore: 100, Usedcores: int64(tt.slicesUsed) * 15,
				MigProfiles: profiles,
			}
			for i := range tt.slicesUsed {
				usage.MigAllocationsInUse = append(usage.MigAllocationsInUse, device.MigAllocation{
					Profile: "1g.5gb", Placement: device.MigPlacement{Start: uint32(i), Size: 1},
				})
			}
			request := device.ContainerDeviceRequest{Nums: 1, Type: NvidiaGPUDevice, Memreq: 4000, Coresreq: tt.coresreq}
			fit, result, reason := dev.Fit([]*device.DeviceUsage{usage}, request, &corev1.Pod{}, &device.NodeInfo{}, &device.PodDevices{})
			if fit != tt.want {
				t.Fatalf("fit=%v, want %v (%s)", fit, tt.want, reason)
			}
			if !fit {
				return
			}
			if got := result[NvidiaGPUDevice][0]; got.Usedmem != 5120 || got.Usedcores != 15 {
				t.Fatalf("charged (%d,%d), want the 1g.5gb profile (5120,15)", got.Usedmem, got.Usedcores)
			}
		})
	}
}

func TestCustomFilterPlansSlicesOfOneContainerJointly(t *testing.T) {
	dev := &NvidiaGPUDevices{}
	usage := &device.DeviceUsage{
		ID: "GPU-a", Mode: MigMode, MigProfiles: a100MigProfiles(),
		MigAllocationsInUse: []device.MigAllocation{{Profile: "1g.5gb", Placement: device.MigPlacement{Start: 6, Size: 1}}},
	}
	// The 5GB slice is queued first; placed sequentially it would take the
	// 3g's last legal span. Planned jointly, the 3g goes first.
	queued := device.ContainerDevices{{UUID: "GPU-a", Usedmem: 5000}}
	if !dev.CustomFilterRule(nil, device.ContainerDeviceRequest{Memreq: 20000}, queued, usage, nil) {
		t.Fatal("5GB + 20GB should fit next to a running 1g at slot 6 when planned together")
	}
	empty := &device.DeviceUsage{ID: "GPU-a", Mode: MigMode, MigProfiles: a100MigProfiles()}
	queued = device.ContainerDevices{{UUID: "GPU-a", Usedmem: 10000}, {UUID: "GPU-a", Usedmem: 10000}}
	if !dev.CustomFilterRule(nil, device.ContainerDeviceRequest{Memreq: 20000}, queued, empty, nil) {
		t.Fatal("10GB + 10GB + 20GB should fill an empty A100")
	}
}

func TestAddResourceUsageCommitsRecordedPlan(t *testing.T) {
	dev := &NvidiaGPUDevices{}
	usage := &device.DeviceUsage{
		ID: "GPU-a", Mode: MigMode, MigProfiles: a100MigProfiles(),
		MigAllocationsInUse: []device.MigAllocation{{Profile: "1g.5gb", Placement: device.MigPlacement{Start: 6, Size: 1}}},
	}
	tentative := device.ContainerDevices{{UUID: "GPU-a", Usedmem: 5000}, {UUID: "GPU-a", Usedmem: 20000}}
	recordMigPlans([]*device.DeviceUsage{usage}, tentative, nil)
	for i := range tentative {
		if err := dev.AddResourceUsage(nil, usage, &tentative[i]); err != nil {
			t.Fatalf("commit slice %d: %v", i, err)
		}
	}
	if tentative[0].CustomInfo[MigProfileCustomInfo] != "1g.5gb" || tentative[0].CustomInfo[MigPlacementCustomInfo] != (device.MigPlacement{Start: 5, Size: 1}) {
		t.Fatalf("first slice = %+v, want 1g.5gb at slot 5", tentative[0].CustomInfo)
	}
	if tentative[1].CustomInfo[MigProfileCustomInfo] != "3g.20gb" || tentative[1].CustomInfo[MigPlacementCustomInfo] != (device.MigPlacement{Start: 0, Size: 4}) {
		t.Fatalf("second slice = %+v, want 3g.20gb at slot 0", tentative[1].CustomInfo)
	}
	if len(usage.MigAllocationsInUse) != 3 || usage.Used != 2 || usage.Usedmem != 5120+20480 {
		t.Fatalf("usage after commit = %+v", usage)
	}
}

func TestAddResourceUsageIgnoresStalePlan(t *testing.T) {
	dev := &NvidiaGPUDevices{}
	usage := &device.DeviceUsage{
		ID: "GPU-a", Mode: MigMode, MigProfiles: a100MigProfiles(),
		MigAllocationsInUse: []device.MigAllocation{{Profile: "1g.5gb", Placement: device.MigPlacement{Start: 0, Size: 1}}},
	}
	ctr := &device.ContainerDevice{UUID: "GPU-a", Usedmem: 5000, CustomInfo: map[string]any{
		MigProfileCustomInfo:   "1g.5gb",
		MigPlacementCustomInfo: device.MigPlacement{Start: 0, Size: 1},
	}}
	if err := dev.AddResourceUsage(nil, usage, ctr); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if ctr.CustomInfo[MigPlacementCustomInfo] == (device.MigPlacement{Start: 0, Size: 1}) {
		t.Fatal("stale placement was committed on top of a running instance")
	}
}

func TestRecordMigPlansClearsStalePlanWhenInfeasible(t *testing.T) {
	usage := &device.DeviceUsage{
		ID: "GPU-a", Mode: MigMode, MigProfiles: a100MigProfiles(),
		MigAllocationsInUse: []device.MigAllocation{
			{Profile: "3g.20gb", Placement: device.MigPlacement{Start: 0, Size: 4}},
			{Profile: "3g.20gb", Placement: device.MigPlacement{Start: 4, Size: 4}},
		},
	}
	tentative := device.ContainerDevices{{UUID: "GPU-a", Usedmem: 5000, CustomInfo: map[string]any{MigProfileCustomInfo: "1g.5gb"}}}
	recordMigPlans([]*device.DeviceUsage{usage}, tentative, nil)
	if _, ok := tentative[0].CustomInfo[MigProfileCustomInfo]; ok {
		t.Fatal("stale plan key should have been removed")
	}
}
