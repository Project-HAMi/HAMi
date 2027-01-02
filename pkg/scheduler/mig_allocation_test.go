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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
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

// A GPU that is lost leaves the node registration while a Pod still runs on it.
// Only reservations that contradict the Pod's own devices are a reason to
// distrust the other GPUs.
func TestGetNodesUsageMigReservationOnUnregisteredGPU(t *testing.T) {
	for _, tc := range []struct {
		name, podDevice string
		wantHealth      bool
	}{
		{name: "the GPU of the Pod is gone", podDevice: "GPU-lost", wantHealth: true},
		{name: "the Pod holds another GPU", podDevice: "GPU-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := newNodeManager()
			nodes.addNode("node1", &device.NodeInfo{
				ID: "node1", Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
				Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {{
					ID: "GPU-a", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Health: true, DeviceVendor: nvidia.NvidiaGPUDevice,
				}}},
			})
			pods := device.NewPodManager()
			pods.AddPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				UID: "pod-1", Name: "pod-1", Namespace: "default",
				Annotations: map[string]string{nvidia.MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-lost","profile":"1g.5gb","placement":{"start":6,"size":1}}]`},
			}}, "node1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: tc.podDevice, Usedmem: 5120, Usedcores: 14}}}})

			s := Scheduler{nodeManager: nodes, podManager: pods}
			nodeNames := []string{"node1"}
			usage, _, _, err := s.getNodesUsage(&nodeNames, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := (*usage)["node1"].Devices.DeviceLists[0].Device
			if got.Health != tc.wantHealth || got.Used != 0 || len(got.MigAllocationsInUse) != 0 {
				t.Fatalf("health %v, used %d, reservations %+v, want health %v and nothing used", got.Health, got.Used, got.MigAllocationsInUse, tc.wantHealth)
			}
		})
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

// TestApplyPeakUsagePreservesMigAllocations covers successive scoreNode calls
// on a shared NodeUsage (topology gang simulation): Used alone is not enough
// when MIG placements are fragmented.
func TestApplyPeakUsagePreservesMigAllocations(t *testing.T) {
	placement := device.MigAllocation{
		Profile:   "1g.5gb",
		Placement: device.MigPlacement{Start: 6, Size: 1},
	}
	node := &NodeUsage{Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{{
		Device: &device.DeviceUsage{ID: "GPU-a", Count: 7, Totalmem: 40960, Totalcore: 100, Mode: nvidia.MigMode},
	}}}}
	app := &NodeUsage{Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{{
		Device: &device.DeviceUsage{
			ID: "GPU-a", Count: 7, Used: 1, Usedmem: 5120, Usedcores: 14,
			Totalmem: 40960, Totalcore: 100, Mode: nvidia.MigMode,
			MigAllocationsInUse: []device.MigAllocation{placement},
		},
	}}}}

	peak := snapshotPeakUsage(node.Devices)
	updatePeakUsage(peak, app)
	applyPeakUsage(node, app, peak)

	got := node.Devices.DeviceLists[0].Device
	if got.Used != 1 || got.Usedmem != 5120 || got.Usedcores != 14 {
		t.Fatalf("usage after applyPeakUsage = used=%d mem=%d cores=%d", got.Used, got.Usedmem, got.Usedcores)
	}
	if len(got.MigAllocationsInUse) != 1 || got.MigAllocationsInUse[0] != placement {
		t.Fatalf("MigAllocationsInUse after applyPeakUsage = %+v, want %+v", got.MigAllocationsInUse, placement)
	}
}

func TestApplyPeakUsageKeepsMigSlicesOfInitAndApp(t *testing.T) {
	initSlice := device.MigAllocation{Profile: "2g.10gb", Placement: device.MigPlacement{Start: 0, Size: 2}}
	appSlice := device.MigAllocation{Profile: "1g.5gb", Placement: device.MigPlacement{Start: 2, Size: 1}}
	usageWith := func(allocations ...device.MigAllocation) *NodeUsage {
		return &NodeUsage{Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{{
			Device: &device.DeviceUsage{ID: "GPU-a", Count: 7, Used: int64(len(allocations)), Mode: nvidia.MigMode, MigAllocationsInUse: allocations},
		}}}}
	}

	node := usageWith()
	peak := snapshotPeakUsage(node.Devices)
	updatePeakUsage(peak, usageWith(initSlice))
	applyPeakUsage(node, usageWith(appSlice), peak)

	got := node.Devices.DeviceLists[0].Device
	if got.Used != 1 {
		t.Fatalf("used after applyPeakUsage = %d, want 1", got.Used)
	}
	if want := []device.MigAllocation{appSlice, initSlice}; !slices.Equal(got.MigAllocationsInUse, want) {
		t.Fatalf("MigAllocationsInUse after applyPeakUsage = %+v, want %+v", got.MigAllocationsInUse, want)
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

func newTestMigFilterScheduler(t *testing.T, nodeName string, dev device.DeviceInfo) (*Scheduler, *fake.Clientset) {
	t.Helper()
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

	s.addNode(nodeName, &device.NodeInfo{
		ID:      nodeName,
		Node:    &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {dev}},
	})
	return s, kubeClient
}

func TestFilterCachesPatchedMigAnnotations(t *testing.T) {
	s, _ := newTestMigFilterScheduler(t, "node1", device.DeviceInfo{
		ID: "GPU-node1", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
		MIGProfiles: []device.MigProfile{{
			Name: "1g.5gb", MemoryMB: 5120, Core: 14,
			Placements: []device.MigPlacement{{Start: 5, Size: 1}, {Start: 6, Size: 1}},
		}},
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
	s, _ := newTestMigFilterScheduler(t, "node2", device.DeviceInfo{
		ID: "GPU-node2", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
		MIGProfiles: []device.MigProfile{{
			Name: "1g.5gb", MemoryMB: 5120, Core: 14,
			Placements: []device.MigPlacement{{Start: 5, Size: 1}, {Start: 6, Size: 1}},
		}},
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
	s, kubeClient := newTestMigFilterScheduler(t, "node-core", device.DeviceInfo{
		ID: "GPU-core", Count: 10, Devmem: 40960, Devcore: 100, Mode: nvidia.HamiCoreMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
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
	s, kubeClient := newTestMigFilterScheduler(t, "node-core", device.DeviceInfo{
		ID: "GPU-core", Count: 10, Devmem: 40960, Devcore: 100, Mode: nvidia.HamiCoreMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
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

func TestOnUpdatePodSkipsStaleUpdateBeforeSyncNodeLocked(t *testing.T) {
	s, _ := newTestMigFilterScheduler(t, "node1", device.DeviceInfo{
		ID: "GPU-node1", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
		MIGProfiles: []device.MigProfile{{
			Name: "1g.5gb", MemoryMB: 5120, Core: 14,
			Placements: []device.MigPlacement{{Start: 5, Size: 1}, {Start: 6, Size: 1}},
		}},
	})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "mig-late-update", Name: "mig-late-update", Namespace: "default"},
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

	// Simulate a late informer update from before Filter's patch: it carries
	// an assigned node so onUpdatePod reaches syncNodeLocked, but lacks the
	// new AllocationID and MigAllocationsAnnotation. syncNodeLocked must reject
	// it without overwriting the cached pod copy.
	stalePod := pod.DeepCopy()
	stalePod.Annotations = map[string]string{
		util.AssignedNodeAnnotations: "node-old",
	}
	s.onUpdatePod(pod, stalePod)

	pi, ok := s.podManager.GetPod(pod)
	if !ok {
		t.Fatalf("expected pod in podManager")
	}
	if pi.Annotations[nvidia.MigAllocationsAnnotation] == "" {
		t.Fatalf("stale update overwrote cached %s annotation", nvidia.MigAllocationsAnnotation)
	}

	usage, _, _, err := s.getNodesUsage(&nodeNames, nil)
	if err != nil {
		t.Fatalf("getNodesUsage() failed: %v", err)
	}
	dev := (*usage)["node1"].Devices.DeviceLists[0].Device
	if !dev.Health {
		t.Fatalf("MIG GPU marked unhealthy after stale onUpdatePod")
	}
	if len(dev.MigAllocationsInUse) != 1 {
		t.Fatalf("MigAllocationsInUse len = %d, want 1", len(dev.MigAllocationsInUse))
	}
}

// The device plugin keeps the slice of an init container until the pod ends, so
// the slices of one pod must be the same or apart.
func TestFilterKeepsMigSlicesOfInitContainers(t *testing.T) {
	starts := func(size uint32, starts ...uint32) []device.MigPlacement {
		placements := make([]device.MigPlacement, len(starts))
		for i, start := range starts {
			placements[i] = device.MigPlacement{Start: start, Size: size}
		}
		return placements
	}
	card := device.DeviceInfo{
		ID: "GPU-node1", Count: 7, Devmem: 40960, Devcore: 100, Mode: nvidia.MigMode, Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true,
		MIGProfiles: []device.MigProfile{
			{Name: "1g.5gb", MemoryMB: 4864, Core: 15, SliceCount: 1, Placements: starts(1, 0, 1, 2, 3, 4, 5, 6)},
			{Name: "2g.10gb", MemoryMB: 9856, Core: 29, SliceCount: 2, Placements: starts(2, 0, 2, 4)},
			{Name: "3g.20gb", MemoryMB: 19968, Core: 43, SliceCount: 3, Placements: starts(4, 0, 4)},
			{Name: "4g.20gb", MemoryMB: 19968, Core: 58, SliceCount: 4, Placements: starts(4, 0)},
			{Name: "7g.40gb", MemoryMB: 40192, Core: 100, SliceCount: 7, Placements: starts(8, 0)},
		},
	}
	always := corev1.ContainerRestartPolicyAlways
	container := func(name string, gpus, memory int64) corev1.Container {
		ctr := corev1.Container{Name: name}
		if gpus > 0 {
			ctr.Resources.Limits = corev1.ResourceList{
				"nvidia.com/gpu":    *resource.NewQuantity(gpus, resource.DecimalSI),
				"nvidia.com/gpumem": *resource.NewQuantity(memory, resource.DecimalSI),
			}
		}
		return ctr
	}
	sidecar := func(memory int64) corev1.Container {
		ctr := container("sidecar", 1, memory)
		ctr.RestartPolicy = &always
		return ctr
	}

	tests := []struct {
		name       string
		init       []corev1.Container
		app        []corev1.Container
		preference string
		quota      int64
		// want lists the slices in container order; nil means the node is refused.
		want []string
	}{
		{name: "same size shares the slice", init: []corev1.Container{container("init", 1, 9000)}, app: []corev1.Container{container("app", 1, 9000)}, want: []string{"2g.10gb@0", "2g.10gb@0"}},
		{name: "larger app", init: []corev1.Container{container("init", 1, 4000)}, app: []corev1.Container{container("app", 1, 9000)}, want: []string{"1g.5gb@0", "2g.10gb@2"}},
		{name: "smaller app", init: []corev1.Container{container("init", 1, 9000)}, app: []corev1.Container{container("app", 1, 4000)}, want: []string{"2g.10gb@0", "1g.5gb@2"}},
		{name: "app needs the whole card", init: []corev1.Container{container("init", 1, 4000)}, app: []corev1.Container{container("app", 1, 40000)}},
		{name: "init has the whole card", init: []corev1.Container{container("init", 1, 40000)}, app: []corev1.Container{container("app", 1, 4000)}, want: []string{"7g.40gb@0", "7g.40gb@0"}},
		{name: "init without a GPU", init: []corev1.Container{container("init", 0, 0)}, app: []corev1.Container{container("app", 1, 40000)}, want: []string{"7g.40gb@0"}},
		{name: "second init", init: []corev1.Container{container("init1", 1, 4000), container("init2", 1, 9000)}, app: []corev1.Container{container("app", 1, 4000)}, want: []string{"1g.5gb@0", "2g.10gb@2", "1g.5gb@0"}},
		{name: "sidecar after init", init: []corev1.Container{container("init", 1, 4000), sidecar(9000)}, app: []corev1.Container{container("app", 1, 4000)}, want: []string{"1g.5gb@0", "2g.10gb@2", "1g.5gb@0"}},
		{name: "one app shares, the other gets a new slice", init: []corev1.Container{container("init", 1, 9000)}, app: []corev1.Container{container("app1", 1, 9000), container("app2", 1, 9000)}, want: []string{"2g.10gb@0", "2g.10gb@0", "2g.10gb@2"}},
		{name: "several slices per container", init: []corev1.Container{container("init", 2, 9000)}, app: []corev1.Container{container("app", 3, 9000)}, want: []string{"2g.10gb@0", "2g.10gb@2", "2g.10gb@0", "2g.10gb@2", "2g.10gb@4"}},
		{name: "two slices with a preference", init: []corev1.Container{container("init", 2, 19000)}, app: []corev1.Container{container("app", 2, 19000)}, preference: "4g", want: []string{"4g.20gb@0", "3g.20gb@4", "4g.20gb@0", "3g.20gb@4"}},
		{name: "quota covers a larger reused slice", init: []corev1.Container{container("init", 1, 9000)}, app: []corev1.Container{container("app", 6, 4000)}, quota: 35000, want: []string{"2g.10gb@0", "2g.10gb@0", "1g.5gb@2", "1g.5gb@3", "1g.5gb@6", "1g.5gb@5", "1g.5gb@4"}},
		{name: "quota is short for a larger reused slice", init: []corev1.Container{container("init", 1, 9000)}, app: []corev1.Container{container("app", 6, 4000)}, quota: 30000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, kubeClient := newTestMigFilterScheduler(t, "node1", card)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{UID: "mig-pod-1", Name: "mig-pod-1", Namespace: "default", Annotations: map[string]string{}},
				Spec:       corev1.PodSpec{InitContainers: tt.init, Containers: tt.app},
			}
			if tt.preference != "" {
				pod.Annotations[nvidia.MigProfilePreference] = tt.preference
			}
			if tt.quota > 0 {
				quota := &corev1.ResourceQuota{
					ObjectMeta: metav1.ObjectMeta{Name: "quota", Namespace: "default"},
					Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"limits.nvidia.com/gpumem": *resource.NewQuantity(tt.quota, resource.DecimalSI)}},
				}
				device.GetLocalCache().AddQuota(quota)
				t.Cleanup(func() { device.GetLocalCache().DelQuota(quota) })
			}
			seedPods(t, s, pod)

			nodeNames := []string{"node1"}
			res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &nodeNames})
			if err != nil {
				t.Fatalf("Filter() failed: %v", err)
			}
			if tt.want == nil {
				if res.NodeNames != nil && len(*res.NodeNames) != 0 {
					t.Fatalf("Filter() NodeNames = %v, want none", *res.NodeNames)
				}
				return
			}
			if res.NodeNames == nil || len(*res.NodeNames) != 1 {
				t.Fatalf("Filter() refused the node: %v", res.FailedNodes)
			}
			patched, err := kubeClient.CoreV1().Pods("default").Get(context.Background(), pod.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			allocations, err := nvidia.DecodeMigAllocations(patched.Annotations[nvidia.MigAllocationsAnnotation])
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, len(allocations))
			held := map[device.MigPlacement]bool{}
			for i, allocation := range allocations {
				got[i] = fmt.Sprintf("%s@%d", allocation.Profile, allocation.Placement.Start)
				held[allocation.Placement] = true
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("slices = %v, want %v", got, tt.want)
			}

			// Other pods must see every slice of this pod.
			usage, _, _, err := s.getNodesUsage(&nodeNames, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, allocation := range (*usage)["node1"].Devices.DeviceLists[0].Device.MigAllocationsInUse {
				delete(held, allocation.Placement)
			}
			if len(held) != 0 {
				t.Errorf("slices missing from the node usage: %v", held)
			}
		})
	}
}
