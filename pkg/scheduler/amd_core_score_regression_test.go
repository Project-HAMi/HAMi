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
	"sort"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestAMDCoreScoreSelectsMostUtilizedGPU(t *testing.T) {
	req := device.ContainerDeviceRequest{Type: amd.AMDDevice, Nums: 1, Memreq: 100, Coresreq: 50}
	cards := []*device.DeviceUsage{
		{ID: "small", Type: amd.AMDDevice, DeviceVendor: amd.AMDDevice, Health: true, Count: 10, Used: 1, Totalmem: 10000, Totalcore: 80, Usedcores: 8},
		{ID: "large", Type: amd.AMDDevice, DeviceVendor: amd.AMDDevice, Health: true, Count: 10, Used: 1, Totalmem: 10000, Totalcore: 120, Usedcores: 24},
	}
	list := policy.DeviceUsageList{Policy: util.GPUSchedulerPolicyBinpack.String()}
	for _, card := range cards {
		score := &policy.DeviceListsScore{Device: card}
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
			score := &policy.DeviceListsScore{Device: card}
			score.ComputeScore(device.ContainerDeviceRequests{amd.AMDDevice: tc.req}, util.DeviceScoringWeights{Core: 1})
			if score.Score != tc.want {
				t.Fatalf("score = %v, want %v", score.Score, tc.want)
			}
		})
	}
}
