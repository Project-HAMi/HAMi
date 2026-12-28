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
	"flag"
	"fmt"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/ascend"
	"github.com/Project-HAMi/HAMi/pkg/device/metax"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
)

// placeOneByOne schedules copies of pod the way Filter does, recording each one
// before the next, and returns how many the node takes.
func placeOneByOne(t *testing.T, s *Scheduler, nodeName string, pod *corev1.Pod, requests device.PodDeviceRequests, limit int) int64 {
	t.Helper()
	names := []string{nodeName}
	for i := range limit {
		replica := pod.DeepCopy()
		replica.Name = fmt.Sprintf("%s-%d", pod.Name, i)
		replica.UID = types.UID(replica.Name)
		usage, _, _, err := s.getNodesUsage(&names, replica)
		assert.NilError(t, err)
		scores, err := s.calcScore(usage, requests, replica, map[string]string{})
		assert.NilError(t, err)
		if len(scores.NodeList) == 0 {
			return int64(i)
		}
		devices := device.CollapseInitContainerUsage(replica, scores.NodeList[0].Devices)
		assert.Assert(t, s.podManager.AddPod(replica, nodeName, devices))
	}
	return int64(limit)
}

// Fit of MetaX sGPU and Ascend looks at the pods on a card, so the capacity
// count has to see the copies it placed before.
func TestCountFittingPodsSeesPlacedCopies(t *testing.T) {
	const ascendType = "Ascend910B3"
	fs := flag.NewFlagSet("ascend", flag.ContinueOnError)
	ascend.ParseConfig(fs)
	assert.NilError(t, fs.Set("enable-ascend", "true"))
	t.Cleanup(func() { assert.NilError(t, fs.Set("enable-ascend", "false")) })
	assert.NilError(t, initTestDevices(t, &config.Config{
		MetaxConfig: metax.MetaxConfig{
			ResourceCountName: "metax-tech.com/gpu", ResourceVCountName: "metax-tech.com/sgpu",
			ResourceVMemoryName: "metax-tech.com/vmemory", ResourceVCoreName: "metax-tech.com/vcore",
		},
		VNPUs: ascend.VNPUs{HamiVnpuMode: ascend.VNPUModeHamiCore, Configs: []ascend.VNPUConfig{{
			CommonWord: ascendType, ChipName: "910B3", ResourceName: "huawei.com/Ascend910B3",
			ResourceMemoryName: "huawei.com/Ascend910B3-memory", ResourceCoreName: "huawei.com/Ascend910B3-core",
			MemoryAllocatable: 65536, MemoryFactor: 1,
		}}},
	}))

	hamiCore := map[string]string{ascend.VNPUModeAnnotation: ascend.VNPUModeHamiCore}
	for _, tc := range []struct {
		name        string
		deviceType  string
		annotations map[string]string
		totalcore   int64
		cores       []int64
		want        int64
	}{
		{"MetaX online", metax.MetaxSGPUDevice, map[string]string{metax.MetaxSGPUAppClass: metax.Online}, 100, []int64{10}, 4},
		{"MetaX offline", metax.MetaxSGPUDevice, map[string]string{metax.MetaxSGPUAppClass: metax.Offline}, 100, []int64{10}, 4},
		{"MetaX without class", metax.MetaxSGPUDevice, nil, 100, []int64{10}, 4},
		{"Ascend shared", ascendType, hamiCore, 150, []int64{50}, 3},
		{"Ascend whole card in two containers", ascendType, hamiCore, 200, []int64{50, 50}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Annotations: map[string]string{ascend.VNPUNodeSelectorAnnotation: "true"}}}
			s := NewScheduler()
			s.addNode(node.Name, &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{tc.deviceType: {{
				ID: "card-0", Type: tc.deviceType, DeviceVendor: tc.deviceType, Count: 4, Devmem: 65536, Devcore: tc.totalcore, Health: true,
			}}}})
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "worker", UID: "worker", Annotations: tc.annotations}}
			var requests device.PodDeviceRequests
			for i, cores := range tc.cores {
				pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: fmt.Sprintf("app-%d", i)})
				requests = append(requests, device.ContainerDeviceRequests{tc.deviceType: {Nums: 1, Type: tc.deviceType, Memreq: 1024, Coresreq: cores}})
			}
			names := []string{node.Name}
			usage, _, _, err := s.getNodesUsage(&names, pod)
			assert.NilError(t, err)
			got := s.countFittingPods((*usage)[node.Name], pod, requests, 4)
			assert.Equal(t, placeOneByOne(t, s, node.Name, pod, requests, 4), tc.want, "placed one by one")
			assert.Equal(t, got, tc.want, "capacity")
		})
	}
}

// An idle card can still have the QoS policy of an earlier pod in the cache.
// The first copy replaces it, so it must not keep the next ones away.
func TestCountFittingPodsIgnoresStaleMetaxQos(t *testing.T) {
	assert.NilError(t, initTestDevices(t, &config.Config{MetaxConfig: metax.MetaxConfig{
		ResourceCountName: "metax-tech.com/gpu", ResourceVCountName: "metax-tech.com/sgpu",
		ResourceVMemoryName: "metax-tech.com/vmemory", ResourceVCoreName: "metax-tech.com/vcore",
	}}))
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
	s := NewScheduler()
	s.addNode(node.Name, &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{metax.MetaxSGPUDevice: {{
		ID: "card-0", Type: metax.MetaxSGPUDevice, DeviceVendor: metax.MetaxSGPUDevice, Count: 4, Devmem: 65536, Devcore: 100, Health: true,
		CustomInfo: map[string]any{"QosPolicy": metax.BestEffort},
	}}}})
	pod := func(name, qos string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID(name), Annotations: map[string]string{metax.MetaxSGPUQosPolicy: qos}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		}
	}
	// A fixed-share pod was placed on the card and is gone again.
	device.GetDevices()[metax.MetaxSGPUDevice].PatchAnnotations(pod("earlier", metax.FixedShare), &map[string]string{}, device.PodDevices{
		metax.MetaxSGPUDevice: {{{UUID: "card-0", Type: metax.MetaxSGPUDevice, Usedcores: 10, CustomInfo: map[string]any{"QosPolicy": metax.BestEffort}}}},
	})

	requests := device.PodDeviceRequests{{metax.MetaxSGPUDevice: {Nums: 1, Type: metax.MetaxSGPUDevice, Memreq: 1024, Coresreq: 10}}}
	names := []string{node.Name}
	for _, qos := range []string{metax.BestEffort, metax.BurstShare} {
		worker := pod("worker", qos)
		usage, _, _, err := s.getNodesUsage(&names, worker)
		assert.NilError(t, err)
		assert.Equal(t, s.countFittingPods((*usage)[node.Name], worker, requests, 4), int64(4), qos)
	}
}
