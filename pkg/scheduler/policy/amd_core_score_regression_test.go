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

package policy

import (
	"sort"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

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
