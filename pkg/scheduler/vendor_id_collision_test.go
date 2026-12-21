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
	"github.com/Project-HAMi/HAMi/pkg/device/biren"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/vastai"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

type accountingCollisionDevice struct{ *fitMockDevice }

func (m *accountingCollisionDevice) AddResourceUsage(_ *corev1.Pod, usage *device.DeviceUsage, _ *device.ContainerDevice) error {
	usage.Used++
	return nil
}

func collisionNode() *device.NodeInfo {
	return &device.NodeInfo{
		ID: "node1", Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
		Devices: map[string][]device.DeviceInfo{
			"mockA": {{ID: "shared-local-id", Type: "mockA", DeviceVendor: "mockA", Count: 2, Devmem: 8192, Devcore: 100, Health: true}},
			"mockB": {{ID: "shared-local-id", Type: "mockB", DeviceVendor: "mockB", Count: 2, Devmem: 8192, Devcore: 100, Health: true}},
		},
	}
}

func TestNodesUsageFromKeepsVendorLocalIDsSeparate(t *testing.T) {
	nodes := newNodeManager()
	nodes.addNode("node1", collisionNode())
	pods := device.NewPodManager()
	pods.AddPod(usagePod("allocated-a"), "node1", device.PodDevices{
		"mockA": {{{UUID: "shared-local-id", Type: "mockA", Usedmem: 2048, Usedcores: 25}}},
	})
	s := Scheduler{nodeManager: nodes, podManager: pods}
	names := []string{"node1"}
	usage, _, _, err := s.nodesUsageFrom(&names, nil, pods.ListPodsInfo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range (*usage)["node1"].Devices.DeviceLists {
		want := int64(0)
		if entry.Device.DeviceVendor == "mockA" {
			want = 2048
		}
		if entry.Device.Usedmem != want {
			t.Errorf("%s used memory = %d, want %d", entry.Device.DeviceVendor, entry.Device.Usedmem, want)
		}
	}
}

func registeredCollidingVendorNode(t *testing.T) *device.NodeInfo {
	t.Helper()
	// Both backends accept this registration format and use 7-0 as an ID in
	// their own GetNodeDevices tests. A mixed node may therefore contain two
	// unrelated cards with the same vendor-local ID.
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mixed-node", Annotations: map[string]string{
		biren.RegisterAnnos:  `[{"id":"7-0","count":1,"devmem":32768,"type":"Biren","health":true}]`,
		vastai.RegisterAnnos: `[{"id":"7-0","count":1,"devmem":32768,"type":"Vastai","health":true}]`,
	}}}
	birenCards, err := (&biren.BirenDevices{}).GetNodeDevices(*node)
	if err != nil {
		t.Fatal(err)
	}
	vastaiBackend := &vastai.VastaiDevices{}
	vastaiCards, err := vastaiBackend.GetNodeDevices(*node)
	if err != nil {
		t.Fatal(err)
	}
	return &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{
		biren.BirenDevice:   {*birenCards[0]},
		vastai.VastaiDevice: {*vastaiCards[0]},
	}}
}

func TestVendorLocalIDCollisionDoesNotRejectVastaiPod(t *testing.T) {
	nodeInfo := registeredCollidingVendorNode(t)
	node := nodeInfo.Node
	vastaiBackend := &vastai.VastaiDevices{}
	nodes := newNodeManager()
	nodes.addNode(node.Name, nodeInfo)
	pods := device.NewPodManager()
	pods.AddPod(usagePod("biren-pod"), node.Name, device.PodDevices{
		biren.BirenDevice: {{{UUID: "7-0", Type: biren.BirenDevice}}},
	})
	s := Scheduler{nodeManager: nodes, podManager: pods}
	names := []string{node.Name}
	usage, _, _, err := s.nodesUsageFrom(&names, nil, pods.ListPodsInfo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var vastaiUsage []*device.DeviceUsage
	for _, entry := range (*usage)[node.Name].Devices.DeviceLists {
		if entry.Device.DeviceVendor == vastai.VastaiDevice {
			vastaiUsage = append(vastaiUsage, entry.Device)
		}
	}
	fit, _, reason := vastaiBackend.Fit(vastaiUsage, device.ContainerDeviceRequest{Nums: 1, Type: vastai.VastaiDevice}, &corev1.Pod{}, nil, nil)
	if !fit {
		t.Fatalf("idle Vastai card rejected after unrelated Biren allocation: %s", reason)
	}
}

func TestVendorLocalIDCollisionDoesNotOverbookBirenPod(t *testing.T) {
	previous := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previous })
	device.DevicesMap = map[string]device.Devices{
		biren.BirenDevice:   &biren.BirenDevices{},
		vastai.VastaiDevice: &vastai.VastaiDevices{},
	}
	nodeInfo := registeredCollidingVendorNode(t)
	pod := &corev1.Pod{}
	usage := buildNodeUsage(nodeInfo, pod)
	usage.Devices.Policy = util.GPUSchedulerPolicyBinpack.String()
	request := device.ContainerDeviceRequests{biren.BirenDevice: {Nums: 1, Type: biren.BirenDevice}}
	allocations := device.PodDevices{}
	if fit, reason := fitInDevices(usage, request, pod, nodeInfo, &allocations, util.DefaultDeviceScoringWeights()); !fit {
		t.Fatalf("first Biren allocation did not fit: %s", reason)
	}
	if fit, _ := fitInDevices(usage, request, pod, nodeInfo, &allocations, util.DefaultDeviceScoringWeights()); fit {
		t.Fatal("a second container was assigned the same count-one Biren card")
	}
}

func TestFitInDevicesChargesMatchingVendorWithSameLocalID(t *testing.T) {
	previous := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previous })
	device.DevicesMap = map[string]device.Devices{
		"mockA": &accountingCollisionDevice{&fitMockDevice{typeName: "mockA", uuid: "shared-local-id"}},
		"mockB": &accountingCollisionDevice{&fitMockDevice{typeName: "mockB", uuid: "shared-local-id"}},
	}
	nodeInfo := collisionNode()
	usage := buildNodeUsage(nodeInfo, &corev1.Pod{})
	usage.Devices.Policy = util.GPUSchedulerPolicyBinpack.String()
	allocations := device.PodDevices{}
	fit, reason := fitInDevices(usage, device.ContainerDeviceRequests{"mockA": {Nums: 1, Type: "mockA", Memreq: 1024}}, &corev1.Pod{}, nodeInfo, &allocations, util.DefaultDeviceScoringWeights())
	if !fit {
		t.Fatalf("expected fit: %s", reason)
	}
	for _, entry := range usage.Devices.DeviceLists {
		want := int64(0)
		if entry.Device.DeviceVendor == "mockA" {
			want = 1
		}
		if entry.Device.Used != want {
			t.Errorf("%s used slots = %d, want %d", entry.Device.DeviceVendor, entry.Device.Used, want)
		}
	}
}

func TestPeakUsageKeepsVendorLocalIDsSeparate(t *testing.T) {
	usage := buildNodeUsage(collisionNode(), &corev1.Pod{})
	peak := snapshotPeakUsage(usage.Devices)
	if len(peak) != 2 {
		t.Fatalf("peak usage tracks %d devices, want both vendor-local IDs", len(peak))
	}
}

func TestReleaseContainerUsageKeepsVendorLocalIDsSeparate(t *testing.T) {
	for _, order := range []string{"other-first", "nvidia-first"} {
		t.Run(order, func(t *testing.T) {
			other := &device.DeviceUsage{ID: "GPU-shared", Type: "mockA", DeviceVendor: "mockA", Used: 2, Usedmem: 3000, Usedcores: 30}
			nv := &device.DeviceUsage{ID: "GPU-shared", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Used: 3, Usedmem: 5000, Usedcores: 50}
			devices := []*device.DeviceUsage{other, nv}
			if order == "nvidia-first" {
				devices[0], devices[1] = devices[1], devices[0]
			}
			node := &NodeUsage{Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{
				{Device: devices[0]}, {Device: devices[1]},
			}}}
			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "first"}}}}
			cached := device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "GPU-shared", Type: nvidia.NvidiaGPUDevice, Usedmem: 2000, Usedcores: 20}}}}
			raw := device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "GPU-shared", Type: nvidia.NvidiaGPUDevice, Usedmem: 2000, Usedcores: 20}}}}
			preparePhaseAwareRefitUsage(node, pod, cached, raw, nvidia.NvidiaGPUDevice, 0, 2000, 20, nil, false)
			if other.Used != 2 || other.Usedmem != 3000 || other.Usedcores != 30 {
				t.Errorf("unrelated vendor usage changed: slots=%d memory=%d cores=%d", other.Used, other.Usedmem, other.Usedcores)
			}
			if nv.Used != 2 || nv.Usedmem != 3000 || nv.Usedcores != 30 {
				t.Errorf("NVIDIA reservation was not released: slots=%d memory=%d cores=%d", nv.Used, nv.Usedmem, nv.Usedcores)
			}
		})
	}
}

func TestNumaRefitPreloadReleasesOnlyNvidiaReservations(t *testing.T) {
	other := &device.DeviceUsage{ID: "GPU-shared", Type: "mockA", DeviceVendor: "mockA", Used: 2, Usedmem: 3000, Usedcores: 30}
	shared := &device.DeviceUsage{ID: "GPU-shared", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Used: 2, Usedmem: 2500, Usedcores: 25}
	newCard := &device.DeviceUsage{ID: "GPU-new", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Used: 1, Usedmem: 1000, Usedcores: 10}
	node := &NodeUsage{Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{
		{Device: other}, {Device: shared}, {Device: newCard},
	}}}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "first"}, {Name: "second"}}}}
	raw := device.PodDevices{nvidia.NvidiaGPUDevice: {
		{{UUID: "GPU-shared", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000, Usedcores: 10}},
		{{UUID: "GPU-new", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000, Usedcores: 10}},
	}}
	preparePhaseAwareRefitUsage(node, pod, raw, raw, nvidia.NvidiaGPUDevice, 0, 1000, 10, map[string]struct{}{"GPU-new": {}}, false)
	if other.Used != 2 || other.Usedmem != 3000 || other.Usedcores != 30 {
		t.Errorf("unrelated vendor usage changed: slots=%d memory=%d cores=%d", other.Used, other.Usedmem, other.Usedcores)
	}
	if shared.Used != 1 || shared.Usedmem != 1500 || shared.Usedcores != 15 {
		t.Errorf("old NVIDIA card usage = (%d, %d, %d), want (1, 1500, 15)", shared.Used, shared.Usedmem, shared.Usedcores)
	}
	if newCard.Used != 1 || newCard.Usedmem != 1000 || newCard.Usedcores != 10 {
		t.Errorf("candidate preload = (%d, %d, %d), want (1, 1000, 10)", newCard.Used, newCard.Usedmem, newCard.Usedcores)
	}
}
