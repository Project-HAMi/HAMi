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
	"math"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestSuperpodNeuronCoreCapacity(t *testing.T) {
	oldDevices := device.DevicesMap
	oldSupport := device.SupportDevices[awsneuron.AWSNeuronDevice]
	_, hadSupport := device.SupportDevices[awsneuron.AWSNeuronDevice]
	t.Cleanup(func() {
		device.DevicesMap = oldDevices
		if hadSupport {
			device.SupportDevices[awsneuron.AWSNeuronDevice] = oldSupport
		} else {
			delete(device.SupportDevices, awsneuron.AWSNeuronDevice)
		}
	})
	backend := awsneuron.InitAWSNeuronDevice(awsneuron.AWSNeuronConfig{})
	device.DevicesMap = map[string]device.Devices{awsneuron.AWSNeuronDevice: backend}

	card := &device.DeviceUsage{ID: "n-AWSNeuron-0", Type: awsneuron.AWSNeuronDevice,
		DeviceVendor: awsneuron.AWSNeuronDevice, Count: 4, Used: 1,
		Totalcore: 0b1111, Usedcores: 0b0011, Health: true}
	request := device.ContainerDeviceRequest{Type: awsneuron.AWSNeuronDevice, Nums: 1, TotalCoresreq: 2}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{}}}}
	node := &NodeUsage{Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{util.SuperPodIDLabel: "sp"}}}, Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{{Device: card}}}}
	requests := device.PodDeviceRequests{{awsneuron.AWSNeuronDevice: request}}

	if fit, _, _ := backend.Fit([]*device.DeviceUsage{card}, request, pod, nil, nil); !fit {
		t.Fatal("one two-core workload should fit")
	}
	capacity := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)
	nodes := map[string]*NodeUsage{"n": node}
	failed := map[string]string{}
	ctx := &superpodContext{totalPods: 2, superpodCapacities: map[string]int64{"sp": capacity}}
	(&Scheduler{}).rejectNodesBySuperpod(ctx, pod, &nodes, failed)
	if capacity != 1 || failed["n"] != common.SuperpodInsufficientCapacity {
		t.Fatalf("capacity %d and rejection %q; want 1 and insufficient capacity", capacity, failed["n"])
	}
}
