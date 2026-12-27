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

func TestFitMatchesPercentageToMigProfileShare(t *testing.T) {
	placements := func(size uint32, starts ...uint32) []device.MigPlacement {
		out := make([]device.MigPlacement, 0, len(starts))
		for _, start := range starts {
			out = append(out, device.MigPlacement{Start: start, Size: size})
		}
		return out
	}
	// Sizes as NVML reports them: each profile is a little below its share of the card.
	rtx := []device.MigProfile{
		{Name: "1g.24gb", MemoryMB: 24192, Core: 25, SliceCount: 1, Placements: placements(3, 0, 3, 6, 9)},
		{Name: "2g.48gb", MemoryMB: 48512, Core: 50, SliceCount: 2, Placements: placements(6, 0, 6)},
		{Name: "4g.96gb", MemoryMB: 97408, Core: 100, SliceCount: 4, Placements: placements(12, 0)},
	}
	a100 := []device.MigProfile{
		{Name: "1g.5gb", MemoryMB: 4864, Core: 15, SliceCount: 1, Placements: placements(1, 0, 1, 2, 3, 4, 5, 6)},
		{Name: "2g.10gb", MemoryMB: 9856, Core: 29, SliceCount: 2, Placements: placements(2, 0, 2, 4)},
		{Name: "3g.20gb", MemoryMB: 19968, Core: 43, SliceCount: 3, Placements: placements(4, 0, 4)},
		{Name: "7g.40gb", MemoryMB: 40192, Core: 100, SliceCount: 7, Placements: placements(8, 0)},
	}
	// Here the 3g profile reports slightly more than half of the card.
	h200 := []device.MigProfile{
		{Name: "1g.18gb", MemoryMB: 18432, Core: 15, SliceCount: 1, Placements: placements(1, 0, 1, 2, 3, 4, 5, 6)},
		{Name: "2g.35gb", MemoryMB: 35840, Core: 29, SliceCount: 2, Placements: placements(2, 0, 2, 4)},
		{Name: "3g.71gb", MemoryMB: 72704, Core: 43, SliceCount: 3, Placements: placements(4, 0, 4)},
		{Name: "7g.141gb", MemoryMB: 144384, Core: 100, SliceCount: 7, Placements: placements(8, 0)},
	}
	for _, tt := range []struct {
		name       string
		totalmem   int64
		profiles   []device.MigProfile
		percentage int64
		wantMem    int64 // 0 means the card must be refused
	}{
		{"whole RTX PRO 6000", 97887, rtx, 100, 97408},
		{"just over half", 97887, rtx, 51, 97408},
		{"half", 97887, rtx, 50, 48512},
		{"just over a quarter", 97887, rtx, 26, 48512},
		{"quarter", 97887, rtx, 25, 24192},
		{"whole A100", 40960, a100, 100, 40192},
		{"half of an A100", 40960, a100, 50, 19968},
		{"quarter of an A100", 40960, a100, 25, 9856},
		{"more than one of eight slices", 40960, a100, 13, 9856},
		{"one of eight slices", 40960, a100, 12, 4864},
		{"half of an H200", 144384, h200, 50, 72704},
		{"more than half of an H200", 144384, h200, 55, 144384},
		{"full card profile not allowed", 97887, rtx[:2], 100, 0},
		{"only the smallest profile allowed", 40960, a100[:1], 14, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dev := InitNvidiaDevice(NvidiaConfig{})
			usage := &device.DeviceUsage{
				ID: "GPU-a", Type: NvidiaGPUDevice, Mode: MigMode, Health: true,
				Count: 7, Totalmem: tt.totalmem, Totalcore: 100, MigProfiles: tt.profiles,
			}
			request := device.ContainerDeviceRequest{Nums: 1, Type: NvidiaGPUDevice, MemPercentagereq: tt.percentage}
			fit, got, reason := dev.Fit([]*device.DeviceUsage{usage}, request, &corev1.Pod{}, &device.NodeInfo{}, &device.PodDevices{})
			if fit != (tt.wantMem > 0) {
				t.Fatalf("fit=%v (%s), want %v", fit, reason, tt.wantMem > 0)
			}
			if fit && got[NvidiaGPUDevice][0].Usedmem != tt.wantMem {
				t.Fatalf("got a %d MB slice, want %d MB", got[NvidiaGPUDevice][0].Usedmem, tt.wantMem)
			}
		})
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
	recordMigPlans([]*device.DeviceUsage{usage}, nil, tentative, nil)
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
	recordMigPlans([]*device.DeviceUsage{usage}, nil, tentative, nil)
	if _, ok := tentative[0].CustomInfo[MigProfileCustomInfo]; ok {
		t.Fatal("stale plan key should have been removed")
	}
}
