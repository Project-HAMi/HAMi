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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

// An empty or blank nvidia.com/vgpu-mode, as a template renders an unset
// value, sets no mode, like an empty use-gputype or use-gpuuuid annotation.
func TestEmptyAllocateModeAllowsEveryMode(t *testing.T) {
	for _, value := range []string{"", "  "} {
		annos := map[string]string{AllocateMode: value}
		for _, mode := range []string{HamiCoreMode, MigMode, CgroupMode} {
			if !AllowsOperatingMode(annos, mode) {
				t.Errorf("vgpu-mode %q refuses %s GPUs", value, mode)
			}
		}
		ok, _ := (&NvidiaGPUDevices{}).checkType(annos, device.DeviceUsage{Type: "NVIDIA-A100", Mode: HamiCoreMode}, device.ContainerDeviceRequest{Type: NvidiaGPUDevice})
		if !ok {
			t.Errorf("checkType refuses a hami-core GPU for vgpu-mode %q", value)
		}

		dev := InitNvidiaDevice(NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceCoreName:             "nvidia.com/gpucores",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
		})
		devices := []*device.DeviceUsage{{ID: "dev-0", Count: 10, Totalmem: 1024, Totalcore: 100, Type: NvidiaGPUDevice, Mode: HamiCoreMode, Health: true}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: annos}}
		request := device.ContainerDeviceRequest{Nums: 1, Memreq: 512, Coresreq: 10, Type: NvidiaGPUDevice}
		if fit, _, reason := dev.Fit(devices, request, pod, &device.NodeInfo{}, &device.PodDevices{}); !fit {
			t.Errorf("vgpu-mode %q: pod does not fit an idle GPU: %s", value, reason)
		}
	}

	// A mode that is set still has to match.
	if AllowsOperatingMode(map[string]string{AllocateMode: MigMode}, HamiCoreMode) {
		t.Error("vgpu-mode mig allows a hami-core GPU")
	}
	if !AllowsOperatingMode(nil, MigMode) {
		t.Error("no vgpu-mode refuses a MIG GPU")
	}
}
