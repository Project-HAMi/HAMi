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
	"fmt"
	"math"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Under the mutex GPU policy every replica needs an idle GPU of its own. The
// small superpod has room for two of the three replicas, the large one for all.
func TestFilterSuperpodMutexCapacity(t *testing.T) {
	resetSuperpodTestDevices(t)
	pods := make([]*corev1.Pod, 3)
	for i := range pods {
		pods[i] = makeGPUPod(fmt.Sprintf("worker-%d", i), "superpod-mutex", "task", 1)
		pods[i].Labels[util.TaskIDLabel] = "task"
		pods[i].Labels[util.SuperpodTotalRequestLabel] = "3"
		pods[i].Annotations = map[string]string{
			util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String(),
			util.GPUSchedulerPolicyAnnotationKey:  util.GPUSchedulerPolicyMutex.String(),
		}
	}
	s := schedulerWithPods(t, pods...)
	t.Cleanup(s.Stop)
	previousClient := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previousClient })
	s.superpodInformersSynced = true

	var nodes []*corev1.Node
	for name, cards := range map[string]int{"small": 2, "large": 4} {
		node := makeNodeWithLabels(name, map[string]string{util.SuperPodIDLabel: name + "-sp"})
		infos := make([]device.DeviceInfo, cards)
		for i := range infos {
			infos[i] = device.DeviceInfo{
				ID: fmt.Sprintf("GPU-%s-%d", name, i), Index: uint(i), Count: 10, Devmem: 8192, Devcore: 100,
				Type: "NVIDIA-Tesla T4", Health: true, DeviceVendor: nvidia.NvidiaGPUDevice,
			}
		}
		s.addNode(name, &device.NodeInfo{ID: name, Node: node, Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: infos}})
		nodes = append(nodes, node)
	}
	s.nodeLister = newTestNodeLister(t, nodes...)

	names := []string{"small", "large"}
	for _, pod := range pods {
		result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
		assert.NilError(t, err)
		assert.Assert(t, result.NodeNames != nil, "%s was not scheduled: %v", pod.Name, result.FailedNodes)
		assert.DeepEqual(t, *result.NodeNames, []string{"large"})
	}
}

func TestCountFittingPodsMutex(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name       string
		policy     string
		gpus       int64
		containers int
		used       []int64
		want       int64
	}{
		{name: "one pod per idle GPU", policy: "mutex", gpus: 1, containers: 1, used: []int64{0, 0}, want: 2},
		{name: "used GPU takes no pod", policy: "mutex", gpus: 1, containers: 1, used: []int64{1, 0}, want: 1},
		{name: "no idle GPU", policy: "mutex", gpus: 1, containers: 1, used: []int64{1, 1}, want: 0},
		{name: "two GPUs per pod", policy: "mutex", gpus: 2, containers: 1, used: []int64{0, 0, 0, 0}, want: 2},
		{name: "containers do not share a GPU", policy: "mutex", gpus: 1, containers: 2, used: []int64{0, 0, 0, 0}, want: 2},
		{name: "mutex in a policy chain", policy: "numa,mutex", gpus: 1, containers: 1, used: []int64{0, 0}, want: 2},
		{name: "shared GPUs", policy: "spread", gpus: 1, containers: 1, used: []int64{1, 0}, want: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := makeGPUPod("worker", "default", "task", tc.gpus)
			pod.UID = types.UID("worker")
			pod.Annotations = map[string]string{util.GPUSchedulerPolicyAnnotationKey: tc.policy}
			for len(pod.Spec.Containers) < tc.containers {
				pod.Spec.Containers = append(pod.Spec.Containers, pod.Spec.Containers[0])
			}
			node := makeNodeUsageWithPhysicalCount("node", nil, len(tc.used), 10, 0)
			for i, entry := range node.Devices.DeviceLists {
				entry.Device.Used = tc.used[i]
			}
			requests, err := device.Resourcereqs(pod)
			assert.NilError(t, err)
			assert.Equal(t, (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64), tc.want)
		})
	}
}

type noFitDevices struct {
	device.Devices
	t *testing.T
}

func (d noFitDevices) Fit([]*device.DeviceUsage, device.ContainerDeviceRequest, *corev1.Pod, *device.NodeInfo, *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	d.t.Error("the capacity count must not call a RemoteGPU Fit, which can refresh the fleet")
	return false, nil, ""
}

func TestCountFittingPodsMutexSkipsRemoteGPUFit(t *testing.T) {
	resetSuperpodTestDevices(t)
	device.DevicesMap[remotegpu.RemoteGPUDevice] = noFitDevices{device.DevicesMap[nvidia.NvidiaGPUDevice], t}
	pod := makeGPUPod("worker", "default", "task", 1)
	pod.Annotations = map[string]string{util.GPUSchedulerPolicyAnnotationKey: "mutex"}
	node := makeNodeUsageWithPhysicalCount("node", nil, 2, 1, 0)
	for _, entry := range node.Devices.DeviceLists {
		entry.Device.Type, entry.Device.DeviceVendor = remotegpu.RemoteGPUDevice, remotegpu.RemoteGPUDevice
	}
	requests := device.PodDeviceRequests{{remotegpu.RemoteGPUDevice: {Nums: 1, Type: remotegpu.RemoteGPUDevice}}}
	assert.Equal(t, (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64), int64(2))
}

func TestCountFittingPodsRemoteGPU(t *testing.T) {
	resetSuperpodTestDevices(t)
	device.DevicesMap[remotegpu.RemoteGPUDevice] = noFitDevices{device.DevicesMap[nvidia.NvidiaGPUDevice], t}
	for _, tc := range []struct {
		name       string
		policy     string
		servers    []string // of the cards, one server when unset
		gpus       int64
		memory     int64
		noLibrary  bool // nothing enforces the memory, cards are taken whole
		containers int
		used       []int64
		want       int64
	}{
		{name: "one pod per idle card", gpus: 1, containers: 1, used: []int64{0, 0}, want: 2},
		{name: "used card takes no pod", gpus: 1, containers: 1, used: []int64{1, 0}, want: 1},
		{name: "two cards per pod", gpus: 2, containers: 1, used: []int64{0, 0, 0}, want: 1},
		{name: "containers share a card", gpus: 1, containers: 2, used: []int64{0, 0}, want: 2},
		{name: "containers too big to share a card", gpus: 1, memory: 5000, containers: 2, used: []int64{0, 0}, want: 1},
		{name: "containers share a whole card", gpus: 1, memory: 5000, noLibrary: true, containers: 2, used: []int64{0}, want: 1},
		{name: "containers small enough to share a card", gpus: 1, memory: 3000, containers: 2, used: []int64{0, 0}, want: 2},
		{name: "containers share a whole card under binpack", policy: "binpack", servers: []string{"a", "b"}, gpus: 1, containers: 2, used: []int64{0, 0}, want: 2},
		{name: "a used card is not given whole under binpack", policy: "binpack", gpus: 1, containers: 1, used: []int64{1, 0}, want: 1},
		{name: "a pod does not span servers", servers: []string{"a", "b"}, gpus: 2, containers: 1, used: []int64{0, 0}, want: 0},
		{name: "a pod does not span servers under binpack", policy: "binpack", servers: []string{"a", "b"}, gpus: 2, memory: 100, containers: 1, used: []int64{9, 9}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := remotegpu.RemoteGPULibImage
			t.Cleanup(func() { remotegpu.RemoteGPULibImage = old })
			remotegpu.RemoteGPULibImage = "projecthami/hami:test"
			if tc.noLibrary {
				remotegpu.RemoteGPULibImage = ""
			}
			pod := makeGPUPod("worker", "default", "task", 1)
			pod.Annotations = map[string]string{util.GPUSchedulerPolicyAnnotationKey: "mutex"}
			if tc.policy != "" {
				pod.Annotations[util.GPUSchedulerPolicyAnnotationKey] = tc.policy
			}
			node := makeNodeUsageWithPhysicalCount("node", nil, len(tc.used), 10, 0)
			for i, entry := range node.Devices.DeviceLists {
				entry.Device.Type, entry.Device.DeviceVendor = remotegpu.RemoteGPUDevice, remotegpu.RemoteGPUDevice
				entry.Device.Used = tc.used[i]
				server := "a"
				if tc.servers != nil {
					server = tc.servers[i]
				}
				entry.Device.ID = server + "/" + entry.Device.ID
			}
			var requests device.PodDeviceRequests
			for range tc.containers {
				requests = append(requests, device.ContainerDeviceRequests{remotegpu.RemoteGPUDevice: {Nums: tc.gpus, Memreq: tc.memory, Type: remotegpu.RemoteGPUDevice}})
			}
			assert.Equal(t, (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64), tc.want)
		})
	}
}
