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
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestGetNodesUsageRestoresMigAllocationByProfileAndPlacement(t *testing.T) {
	nodes := newNodeManager()
	nodes.addNode("node1", &device.NodeInfo{
		ID: "node1", Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
			ID: "GPU-a", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Health: true,
			MIGProfiles: []device.MigProfile{{Name: "1g.5gb", MemoryMB: 5120, Core: 14, Placements: []device.MigPlacement{{Start: 6, Size: 1}}}},
		}}},
	})
	pods := device.NewPodManager()
	pods.AddPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		UID: "pod-1", Name: "pod-1", Namespace: "default",
		Annotations: map[string]string{nvidia.MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-a","profile":"1g.5gb","placement":{"start":6,"size":1},"migUUID":"MIG-a","gpuInstanceID":7,"computeInstanceID":0}]`},
	}}, "node1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "GPU-a", Usedmem: 5120, Usedcores: 14}}}})
	s := Scheduler{nodeManager: nodes, podManager: pods}
	nodeNames := []string{"node1"}
	usage, _, _, err := s.getNodesUsage(&nodeNames, nil)
	if err != nil {
		t.Fatal(err)
	}
	allocations := (*usage)["node1"].Devices.DeviceLists[0].Device.MigAllocationsInUse
	if len(allocations) != 1 || allocations[0].Profile != "1g.5gb" || allocations[0].Placement != (device.MigPlacement{Start: 6, Size: 1}) || !allocations[0].RuntimeReady || allocations[0].GPUInstanceID != 7 || allocations[0].ComputeInstanceID != 0 || allocations[0].MigUUID != "MIG-a" {
		t.Fatalf("restored allocations: %+v", allocations)
	}
}

func TestGetNodesUsageFailsClosedWithoutMigAllocation(t *testing.T) {
	nodes := newNodeManager()
	nodes.addNode("node1", &device.NodeInfo{
		ID: "node1", Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
			ID: "GPU-a", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Health: true,
			MIGProfiles: []device.MigProfile{{Name: "1g.5gb", MemoryMB: 5120, Core: 14, Placements: []device.MigPlacement{{Start: 6, Size: 1}}}},
		}}},
	})
	pods := device.NewPodManager()
	pods.AddPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod-1", Name: "pod-1", Namespace: "default"}}, "node1",
		device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "GPU-a", Usedmem: 5120, Usedcores: 14}}}})
	s := Scheduler{nodeManager: nodes, podManager: pods}
	nodeNames := []string{"node1"}
	usage, _, _, err := s.getNodesUsage(&nodeNames, nil)
	if err != nil {
		t.Fatal(err)
	}
	if (*usage)["node1"].Devices.DeviceLists[0].Device.Health {
		t.Fatal("MIG device must be fail-closed when an allocated Pod lacks profile/placement")
	}
}

func TestGetNodesUsageRestoresUnconsumedMigReservations(t *testing.T) {
	nodes := newNodeManager()
	nodes.addNode("node1", &device.NodeInfo{
		ID: "node1", Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
			ID: "GPU-a", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Health: true,
			MIGProfiles: []device.MigProfile{{Name: "1g.5gb", MemoryMB: 5120, Core: 14, Placements: []device.MigPlacement{{Start: 5, Size: 1}, {Start: 6, Size: 1}}}},
		}}},
	})
	pods := device.NewPodManager()
	pods.AddPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		UID: "pod-1", Name: "pod-1", Namespace: "default",
		Annotations: map[string]string{nvidia.MigAllocationsAnnotation: `[
			{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-a","profile":"1g.5gb","placement":{"start":6,"size":1}},
			{"containerIndex":0,"deviceIndex":1,"gpuUUID":"GPU-a","profile":"1g.5gb","placement":{"start":5,"size":1}}
		]`},
	}}, "node1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "GPU-a", Usedmem: 5120, Usedcores: 14}}}})

	s := Scheduler{nodeManager: nodes, podManager: pods}
	nodeNames := []string{"node1"}
	usage, _, _, err := s.getNodesUsage(&nodeNames, nil)
	if err != nil {
		t.Fatal(err)
	}
	deviceUsage := (*usage)["node1"].Devices.DeviceLists[0].Device
	if !deviceUsage.Health {
		t.Fatal("MIG device should remain healthy when every reservation can be restored")
	}
	allocations := deviceUsage.MigAllocationsInUse
	if len(allocations) != 2 || allocations[0].Placement != (device.MigPlacement{Start: 6, Size: 1}) || allocations[1].Placement != (device.MigPlacement{Start: 5, Size: 1}) {
		t.Fatalf("restored allocations: %+v", allocations)
	}
}

func twoNvidiaDeviceRequest(mode string) (*corev1.Pod, device.ContainerDeviceRequest, device.ContainerDeviceRequests) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "two-nvidia-devices",
			Namespace: "multi-device-test",
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "workload",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu":    resource.MustParse("2"),
				"nvidia.com/gpumem": resource.MustParse("4000"),
			}},
		}}},
	}
	if mode != "" {
		pod.Annotations = map[string]string{nvidia.AllocateMode: mode}
	}
	gpuCount := pod.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"]
	gpuMemory := pod.Spec.Containers[0].Resources.Limits["nvidia.com/gpumem"]
	request := device.ContainerDeviceRequest{
		Nums:   gpuCount.Value(),
		Type:   nvidia.NvidiaGPUDevice,
		Memreq: gpuMemory.Value(),
	}
	return pod, request, device.ContainerDeviceRequests{
		device.InRequestDevices[nvidia.NvidiaGPUDevice]: request,
	}
}

func singleNvidiaGPUNode(mode string, placements []device.MigPlacement) NodeUsage {
	gpu := &device.DeviceUsage{
		ID: "GPU-a", Count: 7, Totalmem: 40960, Totalcore: 100,
		Mode: mode, Type: nvidia.NvidiaGPUDevice, Health: true,
	}
	if mode == nvidia.MigMode {
		gpu.MigProfiles = []device.MigProfile{{
			Name: "1g.5gb", MemoryMB: 5120, Core: 14, Placements: placements,
		}}
	}
	return NodeUsage{
		Node:     &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "single-gpu-node"}},
		NodeInfo: &device.NodeInfo{},
		Devices:  policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{{Device: gpu}}},
	}
}

func TestIsMIGRequest(t *testing.T) {
	migDevices := []*device.DeviceUsage{{Mode: nvidia.MigMode}}
	hamiCoreDevices := []*device.DeviceUsage{{Mode: nvidia.HamiCoreMode}}
	migPod, _, _ := twoNvidiaDeviceRequest(nvidia.MigMode)
	hamiCorePod, _, _ := twoNvidiaDeviceRequest(nvidia.HamiCoreMode)
	nvidiaRequest := device.ContainerDeviceRequest{Type: nvidia.NvidiaGPUDevice}

	tests := []struct {
		name    string
		request device.ContainerDeviceRequest
		devices []*device.DeviceUsage
		pod     *corev1.Pod
		want    bool
	}{
		{
			name: "non-NVIDIA request", request: device.ContainerDeviceRequest{Type: "AMD"},
			devices: migDevices, pod: migPod,
		},
		{
			name: "explicit HAMi-core mode", request: nvidiaRequest,
			devices: migDevices, pod: hamiCorePod,
		},
		{
			name: "MIG mode without Pod", request: nvidiaRequest,
			devices: migDevices, want: true,
		},
		{
			name: "MIG mode annotation", request: nvidiaRequest,
			devices: migDevices, pod: migPod, want: true,
		},
		{
			name: "no MIG device", request: nvidiaRequest,
			devices: hamiCoreDevices,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isMIGRequest(test.request, test.devices, test.pod); got != test.want {
				t.Fatalf("isMIGRequest() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestFitInDevicesAllowsMultipleMigPlacementsOnSingleGPU(t *testing.T) {
	pod, request, requests := twoNvidiaDeviceRequest(nvidia.MigMode)
	node := singleNvidiaGPUNode(nvidia.MigMode, []device.MigPlacement{
		{Start: 0, Size: 1}, {Start: 1, Size: 1}, {Start: 2, Size: 1}, {Start: 3, Size: 1},
		{Start: 4, Size: 1}, {Start: 5, Size: 1}, {Start: 6, Size: 1},
	})

	devPlugin := device.GetDevices()[nvidia.NvidiaGPUDevice]
	directFit, directDevices, directReason := devPlugin.Fit(getNodeResources(node, nvidia.NvidiaGPUDevice), request, pod, node.NodeInfo, &device.PodDevices{})
	if !directFit || len(directDevices[nvidia.NvidiaGPUDevice]) != 2 {
		t.Fatalf("NVIDIA MIG Fit() = %v, devices = %+v, reason = %q; want two legal placements", directFit, directDevices, directReason)
	}

	allocated := make(device.PodDevices)
	fit, reason := fitInDevices(&node, requests, pod, node.NodeInfo, &allocated, util.DefaultDeviceScoringWeights())
	if !fit {
		t.Fatalf("fitInDevices() = false, reason = %q; NVIDIA MIG Fit() accepted the request", reason)
	}
	got := allocated[nvidia.NvidiaGPUDevice]
	if len(got) != 1 || len(got[0]) != 2 || got[0][0].UUID != "GPU-a" || got[0][1].UUID != "GPU-a" {
		t.Fatalf("allocated devices = %+v, want two MIG placements on GPU-a", got)
	}
	firstPlacement, firstOK := got[0][0].CustomInfo[nvidia.MigPlacementCustomInfo].(device.MigPlacement)
	secondPlacement, secondOK := got[0][1].CustomInfo[nvidia.MigPlacementCustomInfo].(device.MigPlacement)
	if !firstOK || !secondOK || firstPlacement == secondPlacement {
		t.Fatalf("allocated placements = %+v, %+v, want two distinct placements", firstPlacement, secondPlacement)
	}
}

func TestFitInDevicesRejectsInsufficientMigPlacementsOnSingleGPU(t *testing.T) {
	pod, request, requests := twoNvidiaDeviceRequest(nvidia.MigMode)
	node := singleNvidiaGPUNode(nvidia.MigMode, []device.MigPlacement{{Start: 6, Size: 1}})

	devPlugin := device.GetDevices()[nvidia.NvidiaGPUDevice]
	directFit, _, directReason := devPlugin.Fit(getNodeResources(node, nvidia.NvidiaGPUDevice), request, pod, node.NodeInfo, &device.PodDevices{})
	if directFit || common.ParseReason(directReason)[common.CardMigTopologyInfeasible] != 1 {
		t.Fatalf("NVIDIA MIG Fit() = %v, reason = %q; want placement infeasibility", directFit, directReason)
	}

	allocated := make(device.PodDevices)
	fit, reason := fitInDevices(&node, requests, pod, node.NodeInfo, &allocated, util.DefaultDeviceScoringWeights())
	if fit {
		t.Fatalf("fitInDevices() = true, devices = %+v; want insufficient placement failure", allocated)
	}
	if reason != directReason {
		t.Fatalf("fitInDevices() reason = %q, want MIG Fit() reason %q", reason, directReason)
	}
}

func TestFitInDevicesRetainsPhysicalCountCheckForNonMigGPU(t *testing.T) {
	pod, _, requests := twoNvidiaDeviceRequest(nvidia.HamiCoreMode)
	node := singleNvidiaGPUNode(nvidia.HamiCoreMode, nil)
	allocated := make(device.PodDevices)

	fit, reason := fitInDevices(&node, requests, pod, node.NodeInfo, &allocated, util.DefaultDeviceScoringWeights())
	if fit || common.ParseReason(reason)[common.NodeInsufficientDevice] != 1 {
		t.Fatalf("fitInDevices() = %v, reason = %q, devices = %+v; want physical-device-count rejection", fit, reason, allocated)
	}
}

func TestFilterCachesPatchedMigAnnotations(t *testing.T) {
	if err := initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem",
		ResourceCoreName: "nvidia.com/gpucores", DefaultGPUNum: 1,
	}}); err != nil {
		t.Fatalf("initTestDevices() failed: %v", err)
	}

	s := NewScheduler()
	s.quotaManager = &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}
	kubeClient := fake.NewClientset()
	oldClient := client.KubeClient
	client.KubeClient = kubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	s.kubeClient = kubeClient

	s.addNode("node1", &device.NodeInfo{
		ID:   "node1",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
			ID: "GPU-node1", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
			MIGProfiles: []device.MigProfile{{
				Name: "1g.5gb", MemoryMB: 5120, Core: 14,
				Placements: []device.MigPlacement{{Start: 5, Size: 1}, {Start: 6, Size: 1}},
			}},
		}}},
	})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "mig-pod-1", Name: "mig-pod-1", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu":    resource.MustParse("1"),
				"nvidia.com/gpumem": resource.MustParse("5120"),
			}},
		}}},
	}
	seedPods(t, s, pod)

	nodeNames := []string{"node1"}
	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &nodeNames})
	if err != nil {
		t.Fatalf("Filter() failed: %v", err)
	}
	if res.NodeNames == nil || len(*res.NodeNames) != 1 || (*res.NodeNames)[0] != "node1" {
		t.Fatalf("Filter() NodeNames = %v, want [node1]", res.NodeNames)
	}

	// Before the pod informer delivers Filter's patch, the cached pod must
	// still carry the MIG reservation so getNodesUsage keeps the GPU healthy.
	usage, _, _, err := s.getNodesUsage(&nodeNames, nil)
	if err != nil {
		t.Fatalf("getNodesUsage() failed: %v", err)
	}
	dev := (*usage)["node1"].Devices.DeviceLists[0].Device
	if !dev.Health {
		t.Fatalf("MIG GPU marked unhealthy right after Filter before informer sync")
	}
	if len(dev.MigAllocationsInUse) != 1 {
		t.Fatalf("MigAllocationsInUse len = %d, want 1", len(dev.MigAllocationsInUse))
	}
	if pod.Annotations[nvidia.MigAllocationsAnnotation] != "" {
		t.Fatalf("Filter mutated caller's pod.Annotations")
	}
}

func TestFilterReplacesStaleMigAnnotationsInCache(t *testing.T) {
	if err := initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem",
		ResourceCoreName: "nvidia.com/gpucores", DefaultGPUNum: 1,
	}}); err != nil {
		t.Fatalf("initTestDevices() failed: %v", err)
	}

	s := NewScheduler()
	s.quotaManager = &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}
	kubeClient := fake.NewClientset()
	oldClient := client.KubeClient
	client.KubeClient = kubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	s.kubeClient = kubeClient

	s.addNode("node2", &device.NodeInfo{
		ID:   "node2",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2"}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
			ID: "GPU-node2", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
			MIGProfiles: []device.MigProfile{{
				Name: "1g.5gb", MemoryMB: 5120, Core: 14,
				Placements: []device.MigPlacement{{Start: 5, Size: 1}, {Start: 6, Size: 1}},
			}},
		}}},
	})

	// Simulate a pod re-filtered onto node2 whose incoming object still carries
	// node1's stale MIG annotation from a previous failed bind.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: "mig-pod-2", Name: "mig-pod-2", Namespace: "default",
			Annotations: map[string]string{
				nvidia.MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-node1","profile":"1g.5gb","placement":{"start":6,"size":1}}]`,
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu":    resource.MustParse("1"),
				"nvidia.com/gpumem": resource.MustParse("5120"),
			}},
		}}},
	}
	seedPods(t, s, pod)

	nodeNames := []string{"node2"}
	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &nodeNames})
	if err != nil {
		t.Fatalf("Filter() failed: %v", err)
	}
	if res.NodeNames == nil || len(*res.NodeNames) != 1 || (*res.NodeNames)[0] != "node2" {
		t.Fatalf("Filter() NodeNames = %v, want [node2]", res.NodeNames)
	}

	usage, _, _, err := s.getNodesUsage(&nodeNames, nil)
	if err != nil {
		t.Fatalf("getNodesUsage() failed: %v", err)
	}
	dev := (*usage)["node2"].Devices.DeviceLists[0].Device
	if !dev.Health {
		t.Fatalf("node2 MIG GPU marked unhealthy due to stale node1 MIG annotation in cache")
	}
	if len(dev.MigAllocationsInUse) != 1 {
		t.Fatalf("MigAllocationsInUse len = %d, want 1", len(dev.MigAllocationsInUse))
	}
}

func TestFilterDeletesStaleMigAnnotationOnNonMigPlacement(t *testing.T) {
	if err := initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem",
		ResourceCoreName: "nvidia.com/gpucores", DefaultGPUNum: 1,
	}}); err != nil {
		t.Fatalf("initTestDevices() failed: %v", err)
	}

	s := NewScheduler()
	s.quotaManager = &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}
	kubeClient := fake.NewClientset()
	oldClient := client.KubeClient
	client.KubeClient = kubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	s.kubeClient = kubeClient

	s.addNode("node-core", &device.NodeInfo{
		ID:   "node-core",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-core"}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
			ID: "GPU-core", Count: 10, Devmem: 40960, Devcore: 100, Mode: nvidia.HamiCoreMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
		}}},
	})

	// Simulate a pod previously placed on a MIG node being re-filtered onto a
	// hami-core node. The stale MIG annotation must be removed from both the
	// cache copy and the live API pod.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: "mig-to-core", Name: "mig-to-core", Namespace: "default",
			Annotations: map[string]string{
				nvidia.MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-mig","profile":"1g.5gb","placement":{"start":6,"size":1}}]`,
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu":    resource.MustParse("1"),
				"nvidia.com/gpumem": resource.MustParse("5120"),
			}},
		}}},
	}
	seedPods(t, s, pod)

	nodeNames := []string{"node-core"}
	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &nodeNames})
	if err != nil {
		t.Fatalf("Filter() failed: %v", err)
	}
	if res.NodeNames == nil || len(*res.NodeNames) != 1 || (*res.NodeNames)[0] != "node-core" {
		t.Fatalf("Filter() NodeNames = %v, want [node-core]", res.NodeNames)
	}

	live, err := kubeClient.CoreV1().Pods("default").Get(context.Background(), "mig-to-core", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get() failed: %v", err)
	}
	if _, exists := live.Annotations[nvidia.MigAllocationsAnnotation]; exists {
		t.Fatalf("stale %s remained on API pod after non-MIG Filter: %q", nvidia.MigAllocationsAnnotation, live.Annotations[nvidia.MigAllocationsAnnotation])
	}
	pi, ok := s.podManager.GetPod(pod)
	if !ok {
		t.Fatalf("expected pod in podManager")
	}
	if _, exists := pi.Annotations[nvidia.MigAllocationsAnnotation]; exists {
		t.Fatalf("stale %s remained on cached pod after non-MIG Filter", nvidia.MigAllocationsAnnotation)
	}
}

func TestFilterDeletesStaleMigAnnotationWhenListerLags(t *testing.T) {
	if err := initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem",
		ResourceCoreName: "nvidia.com/gpucores", DefaultGPUNum: 1,
	}}); err != nil {
		t.Fatalf("initTestDevices() failed: %v", err)
	}

	s := NewScheduler()
	s.quotaManager = &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}
	kubeClient := fake.NewClientset()
	oldClient := client.KubeClient
	client.KubeClient = kubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	s.kubeClient = kubeClient

	s.addNode("node-core", &device.NodeInfo{
		ID:   "node-core",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-core"}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
			ID: "GPU-core", Count: 10, Devmem: 40960, Devcore: 100, Mode: nvidia.HamiCoreMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
		}}},
	})

	// Incoming pod (and lister copy) does not have the MIG annotation yet,
	// while the live API server pod already carries the stale MIG annotation.
	apiPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: "mig-lag", Name: "mig-lag", Namespace: "default",
			Annotations: map[string]string{
				nvidia.MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-mig","profile":"1g.5gb","placement":{"start":6,"size":1}}]`,
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu":    resource.MustParse("1"),
				"nvidia.com/gpumem": resource.MustParse("5120"),
			}},
		}}},
	}
	listerPod := apiPod.DeepCopy()
	delete(listerPod.Annotations, nvidia.MigAllocationsAnnotation)
	s.podLister = newTestPodLister(t, listerPod)
	seedPods(t, s, apiPod)

	nodeNames := []string{"node-core"}
	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: listerPod, NodeNames: &nodeNames})
	if err != nil {
		t.Fatalf("Filter() failed: %v", err)
	}
	if res.NodeNames == nil || len(*res.NodeNames) != 1 || (*res.NodeNames)[0] != "node-core" {
		t.Fatalf("Filter() NodeNames = %v, want [node-core]", res.NodeNames)
	}

	live, err := kubeClient.CoreV1().Pods("default").Get(context.Background(), "mig-lag", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get() failed: %v", err)
	}
	if _, exists := live.Annotations[nvidia.MigAllocationsAnnotation]; exists {
		t.Fatalf("stale %s remained on API pod when lister lagged: %q", nvidia.MigAllocationsAnnotation, live.Annotations[nvidia.MigAllocationsAnnotation])
	}
}

func TestFilterRestoresPreviousReservationOnConflict(t *testing.T) {
	if err := initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem",
		ResourceCoreName: "nvidia.com/gpucores", DefaultGPUNum: 1,
	}}); err != nil {
		t.Fatalf("initTestDevices() failed: %v", err)
	}

	s := NewScheduler()
	s.quotaManager = &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}
	kubeClient := fake.NewClientset()
	kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, apierrors.NewConflict(corev1.Resource("pods"), action.(k8stesting.PatchAction).GetName(), fmt.Errorf("object has been modified"))
	})
	oldClient := client.KubeClient
	client.KubeClient = kubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	s.kubeClient = kubeClient

	s.addNode("node-mig", &device.NodeInfo{
		ID:   "node-mig",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-mig"}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
			ID: "GPU-mig", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
			MIGProfiles: []device.MigProfile{{Name: "1g.5gb", MemoryMB: 5120, Core: 14, Placements: []device.MigPlacement{{Start: 6, Size: 1}}}},
		}}},
	})
	s.addNode("node-core", &device.NodeInfo{
		ID:   "node-core",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-core"}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
			ID: "GPU-core", Count: 10, Devmem: 40960, Devcore: 100, Mode: nvidia.HamiCoreMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
		}}},
	})

	prevPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: "conflict-pod", Name: "conflict-pod", Namespace: "default", ResourceVersion: "10",
			Annotations: map[string]string{
				nvidia.MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-mig","profile":"1g.5gb","placement":{"start":6,"size":1}}]`,
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu":    resource.MustParse("1"),
				"nvidia.com/gpumem": resource.MustParse("5120"),
			}},
		}}},
	}
	prevDevices := device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "GPU-mig", Type: nvidia.NvidiaGPUDevice, Usedmem: 5120, Usedcores: 14}}}}
	s.podManager.AddPodWithRawDevices(prevPod, "node-mig", prevDevices, prevDevices)
	s.podManager.UpdatePodDevice(prevPod, prevDevices)
	s.quotaManager.AddUsage(prevPod, prevDevices)
	s.recordFilterWrite(prevPod.UID, map[string]string{util.AssignedNodeAnnotations: "node-mig"})
	s.podLister = newTestPodLister(t, prevPod)
	seedPods(t, s, prevPod)

	nodeNames := []string{"node-core"}
	_, err := s.Filter(extenderv1.ExtenderArgs{Pod: prevPod, NodeNames: &nodeNames})
	if !apierrors.IsConflict(err) {
		t.Fatalf("Filter() err = %v, want conflict", err)
	}

	pi, ok := s.podManager.GetPod(prevPod)
	if !ok {
		t.Fatalf("previous reservation was dropped after conflict")
	}
	if pi.NodeID != "node-mig" {
		t.Fatalf("restored NodeID = %q, want node-mig", pi.NodeID)
	}
	if !pi.InitContainerResourceReleased {
		t.Fatalf("InitContainerResourceReleased was not restored after conflict")
	}
	if _, hasFilterWrite := s.filterWrites[prevPod.UID]; !hasFilterWrite {
		t.Fatalf("previous filterWrite record was dropped after conflict")
	}
	quota := s.quotaManager.GetResourceQuota()["default"]
	if quota == nil || (*quota)["nvidia.com/gpumem"] == nil || (*quota)["nvidia.com/gpumem"].Used != 5120 {
		t.Fatalf("expected restored quota usage 5120, got %+v", quota)
	}
}
