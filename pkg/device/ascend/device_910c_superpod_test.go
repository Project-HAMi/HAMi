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

package ascend

import (
	"fmt"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
)

// Module pair allocation was introduced for SuperPod environments (#1610), and
// #2005 added the SuperPod gate to MutateAdmission but not to Fit. In split
// mode an odd request therefore passed admission and was then rejected on every
// node, because the pair combination selects whole cards and returns more
// devices than requested.
func TestAscend910C_FitSplitModeOddRequestSchedulable(t *testing.T) {
	dev := &Devices{config: VNPUConfig{CommonWord: Ascend910CType}, vnpuMode: VNPUModeHamiCore}
	devices := make([]*device.DeviceUsage, 0, 8)
	for i := range 8 {
		devices = append(devices, &device.DeviceUsage{
			ID:        fmt.Sprintf("npu-%d", i),
			Index:     uint(i),
			Count:     100,
			Totalmem:  65536,
			Totalcore: 100,
			Health:    true,
		})
	}
	// Fit is invoked after MutateAdmission, which infers hami-core mode from
	// this core request. Model that admission result explicitly here.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: map[string]string{VNPUModeAnnotation: VNPUModeHamiCore}}}
	request := device.ContainerDeviceRequest{Nums: 3, Type: Ascend910CType, Memreq: 16384, Coresreq: 20}

	fit, tmpDevs, reason := dev.Fit(devices, request, pod, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true, reason)
	assert.Equal(t, len(tmpDevs[Ascend910CType]), 3)
}

// With superPod set, MutateAdmission rounds a 910C request of 1 up to a module
// pair of 2. That rewrite is not a request for several vNPUs, so a pod without
// a vnpu-mode annotation that asks for a template slice must still fit a
// template node, as the same pod with an explicit template mode does.
func TestAscend910C_SuperPodModeAgnosticVNPUFits(t *testing.T) {
	dev := &Devices{
		config: VNPUConfig{
			CommonWord:         Ascend910CType,
			ResourceName:       "huawei.com/Ascend910C",
			ResourceMemoryName: "huawei.com/Ascend910C-memory",
			MemoryAllocatable:  65536,
			MemoryCapacity:     65536,
			SuperPod:           true,
			Templates: []Template{
				{Name: "vir05_1c_16g", Memory: 16384, AICore: 5, AICPU: 1},
				{Name: "vir10_3c_32g", Memory: 32768, AICore: 10, AICPU: 3},
			},
		},
		vnpuMode: VNPUModeTemplate,
	}
	devices := make([]*device.DeviceUsage, 0, 4)
	for i := range 4 {
		devices = append(devices, &device.DeviceUsage{
			ID: fmt.Sprintf("npu-%d", i), Index: uint(i), Type: Ascend910CType,
			Count: 4, Totalmem: 65536, Totalcore: 20, Health: true,
		})
	}
	templateNode := &device.NodeInfo{Node: &corev1.Node{}}

	for _, tc := range []struct {
		name string
		mode string
	}{
		{name: "no vnpu-mode", mode: ""},
		{name: "template", mode: VNPUModeTemplate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctr := corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"huawei.com/Ascend910C":        resource.MustParse("1"),
				"huawei.com/Ascend910C-memory": resource.MustParse("16384"),
			}}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: map[string]string{}}}
			if tc.mode != "" {
				pod.Annotations[VNPUModeAnnotation] = tc.mode
			}
			ok, err := dev.MutateAdmission(&ctr, pod)
			assert.NilError(t, err)
			assert.Assert(t, ok)
			request, err := dev.GenerateResourceRequests(&ctr)
			assert.NilError(t, err)
			assert.Equal(t, request.Nums, int64(2))

			fit, allocation, reason := dev.Fit(devices, request, pod, templateNode, &device.PodDevices{})
			assert.Assert(t, fit, reason)
			assert.Equal(t, len(allocation[Ascend910CType]), 2)
			for _, d := range allocation[Ascend910CType] {
				assert.Equal(t, d.Usedmem, int64(16384))
			}
		})
	}

	t.Run("no vnpu-mode, two modules stay ModeNotFit", func(t *testing.T) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: map[string]string{}}}
		request := device.ContainerDeviceRequest{Nums: 4, Type: Ascend910CType, Memreq: 16384}
		fit, _, reason := dev.Fit(devices, request, pod, templateNode, &device.PodDevices{})
		assert.Assert(t, !fit)
		assert.Equal(t, reason, common.GenReason(map[string]int{common.ModeNotFit: 4}, 4))
	})
}
