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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

// Scoring treats a request as a MIG request on the GPUs Fit gives it: an
// empty vgpu-mode sets no mode, so MIG GPUs count as they do without it.
func TestIsMIGRequestWithEmptyAllocateMode(t *testing.T) {
	devices := []*device.DeviceUsage{{ID: "gpu-0", Mode: nvidia.MigMode}}
	request := device.ContainerDeviceRequest{Type: nvidia.NvidiaGPUDevice, Nums: 1}
	for _, tc := range []struct {
		annotations map[string]string
		want        bool
	}{
		{annotations: nil, want: true},
		{annotations: map[string]string{nvidia.AllocateMode: ""}, want: true},
		{annotations: map[string]string{nvidia.AllocateMode: " "}, want: true},
		{annotations: map[string]string{nvidia.AllocateMode: nvidia.MigMode}, want: true},
		{annotations: map[string]string{nvidia.AllocateMode: nvidia.HamiCoreMode}, want: false},
	} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: tc.annotations}}
		if got := isMIGRequest(request, devices, pod); got != tc.want {
			t.Errorf("annotations %v: isMIGRequest = %v, want %v", tc.annotations, got, tc.want)
		}
	}
}
