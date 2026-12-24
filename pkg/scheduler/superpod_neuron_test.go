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
	"reflect"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/tecorigin"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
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
	if capacity != 1 || common.ParseReason(failed["n"])[common.SuperpodInsufficientCapacity] != 1 {
		t.Fatalf("capacity %d and rejection %q; want 1 and insufficient capacity", capacity, failed["n"])
	}
}

func TestSuperpodCapacityMultiCardCoreRequests(t *testing.T) {
	previous := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previous })
	for _, tc := range []struct {
		name, resourceName, quantity string
		backend                      device.Devices
		node                         *corev1.Node
	}{
		{name: "neuron six cores", resourceName: "aws.amazon.com/neuroncore", quantity: "6", backend: awsneuron.InitAWSNeuronDevice(awsneuron.AWSNeuronConfig{ResourceCountName: "aws.amazon.com/neuron", ResourceCoreName: "aws.amazon.com/neuroncore"}), node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "neuron", Labels: map[string]string{"node.kubernetes.io/instance-type": "inf1.6xlarge"}}, Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"aws.amazon.com/neuron": resource.MustParse("2"), "aws.amazon.com/neuroncore": resource.MustParse("8")}}}},
		{name: "tecorigin five cores", resourceName: "tecorigin.com/gpucore", quantity: "5", backend: tecorigin.InitTecoDevice(tecorigin.TecoConfig{ResourceCountName: "tecorigin.com/gpucore"}), node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "teco", Annotations: map[string]string{tecorigin.RegisterAnnosHami: "SN123432552,4,15296,15,Tecorigin,0,true,0,hami-core:SN123432553,4,15296,15,Tecorigin,0,true,1,hami-core:"}}}},
	} {
		for _, scenario := range []struct {
			name     string
			quantity string
			used     [2]int64
			cards    int
			want     int64
		}{
			{name: "empty multi-card", quantity: tc.quantity, cards: 2, want: 1},
			{name: "partially occupied multi-card", quantity: tc.quantity, used: [2]int64{1, 0}, cards: 2, want: 1},
			{name: "two single-card replicas", quantity: "2", used: [2]int64{0, 15}, cards: 1, want: 2},
			{name: "partially occupied single-card", quantity: "2", used: [2]int64{3, 15}, cards: 1, want: 1},
			{name: "insufficient free cores", quantity: tc.quantity, used: [2]int64{7, 7}},
		} {
			t.Run(tc.name+"/"+scenario.name, func(t *testing.T) {
				vendor := tc.backend.CommonWord()
				device.DevicesMap = map[string]device.Devices{vendor: tc.backend}
				infos, err := tc.backend.GetNodeDevices(*tc.node)
				if err != nil {
					t.Fatal(err)
				}
				if len(infos) != 2 {
					t.Fatalf("got %d devices, want 2", len(infos))
				}
				registered := make([]device.DeviceInfo, 0, len(infos))
				for _, info := range infos {
					registered = append(registered, *info)
				}
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceName(tc.resourceName): resource.MustParse(scenario.quantity)}}}}}}
				request, err := tc.backend.GenerateResourceRequests(&pod.Spec.Containers[0])
				if err != nil {
					t.Fatal(err)
				}
				info := &device.NodeInfo{ID: tc.node.Name, Node: tc.node, Devices: map[string][]device.DeviceInfo{vendor: registered}}
				node := buildNodeUsage(info, pod)
				candidates := make([]*device.DeviceUsage, 0, 2)
				for i, d := range node.Devices.DeviceLists {
					d.Device.Usedcores = scenario.used[i]
					if scenario.used[i] != 0 {
						d.Device.Used = 1
					}
					candidates = append(candidates, d.Device)
				}
				fit, placed, reason := tc.backend.Fit(candidates, request, pod, info, &device.PodDevices{})
				if fit != (scenario.want > 0) || len(placed[vendor]) != scenario.cards {
					t.Fatalf("backend fit = %v allocations = %v reason = %s", fit, placed, reason)
				}
				requests := device.PodDeviceRequests{{vendor: request}}
				if got := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64); got != scenario.want {
					t.Fatalf("capacity = %d, want %d", got, scenario.want)
				}
			})
		}
	}
}

func TestMaskCapacityContainerPhasesAndInputIsolation(t *testing.T) {
	oldDevices := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = oldDevices })
	for _, tc := range []struct {
		name     string
		backend  device.Devices
		resource corev1.ResourceName
	}{
		{"neuron", awsneuron.InitAWSNeuronDevice(awsneuron.AWSNeuronConfig{ResourceCoreName: "aws.amazon.com/neuroncore"}), "aws.amazon.com/neuroncore"},
		{"tecorigin", tecorigin.InitTecoDevice(tecorigin.TecoConfig{ResourceCountName: "tecorigin.com/gpucore"}), "tecorigin.com/gpucore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vendor := tc.backend.CommonWord()
			device.DevicesMap = map[string]device.Devices{vendor: tc.backend}
			container := func(name, cores string) corev1.Container {
				return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{tc.resource: resource.MustParse(cores)}}}
			}
			always := corev1.ContainerRestartPolicyAlways
			sidecar := container("sidecar", "1")
			sidecar.RestartPolicy = &always
			for _, scenario := range []struct {
				name      string
				init, app []corev1.Container
				want      int64
			}{
				{"two app containers", nil, []corev1.Container{container("a", "2"), container("b", "2")}, 1},
				{"ordinary init peak", []corev1.Container{container("init", "3")}, []corev1.Container{container("app", "2")}, 1},
				{"sidecar with app", []corev1.Container{sidecar}, []corev1.Container{container("app", "1")}, 2},
				{"sidecar and ordinary init", []corev1.Container{sidecar, container("init", "2")}, []corev1.Container{container("app", "1")}, 1},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "phase-test", Annotations: map[string]string{"test": "value"}}, Spec: corev1.PodSpec{InitContainers: scenario.init, Containers: scenario.app}}
					n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: map[string]string{"test": "value"}}}
					card := &device.DeviceUsage{ID: "card", Type: vendor, DeviceVendor: vendor, Count: 4, Totalcore: 15, Health: true, CustomInfo: map[string]any{awsneuron.AWSNodeType: "inf1.24xlarge"}}
					info := &device.NodeInfo{ID: n.Name, Node: n.DeepCopy(), Devices: map[string][]device.DeviceInfo{vendor: {{ID: "card", Count: 4, Devcore: 15, CustomInfo: map[string]any{"test": "value"}}}}}
					node := &NodeUsage{Node: n, NodeInfo: info, Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{{Device: card}}}}
					beforeNode, beforePod := node.DeepCopy(), pod.DeepCopy()
					var requests device.PodDeviceRequests
					for _, ctr := range append(append([]corev1.Container{}, scenario.init...), scenario.app...) {
						r, err := tc.backend.GenerateResourceRequests(&ctr)
						if err != nil {
							t.Fatal(err)
						}
						requests = append(requests, device.ContainerDeviceRequests{vendor: r})
					}
					got := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)
					if got != scenario.want {
						t.Fatalf("capacity = %d, want %d", got, scenario.want)
					}
					if !reflect.DeepEqual(node, beforeNode) || !reflect.DeepEqual(pod, beforePod) {
						t.Fatal("replay changed original node usage, node info or pod")
					}
				})
			}
		})
	}
}

func TestMaskCapacityReplayCopiesOnlyDevices(t *testing.T) {
	oldDevices := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = oldDevices })
	backend := awsneuron.InitAWSNeuronDevice(awsneuron.AWSNeuronConfig{ResourceCountName: "aws.amazon.com/neuron", ResourceCoreName: "aws.amazon.com/neuroncore"})
	vendor := backend.CommonWord()
	device.DevicesMap = map[string]device.Devices{vendor: backend}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "trn", Labels: map[string]string{"node.kubernetes.io/instance-type": "trn1.32xlarge"}}, Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"aws.amazon.com/neuron": resource.MustParse("16"), "aws.amazon.com/neuroncore": resource.MustParse("64")}}}
	infos, err := backend.GetNodeDevices(*n)
	if err != nil {
		t.Fatal(err)
	}
	registered := make([]device.DeviceInfo, 0, len(infos))
	for _, info := range infos {
		registered = append(registered, *info)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"aws.amazon.com/neuroncore": resource.MustParse("1")}}}}}}
	request, err := backend.GenerateResourceRequests(&pod.Spec.Containers[0])
	if err != nil {
		t.Fatal(err)
	}
	node := buildNodeUsage(&device.NodeInfo{ID: n.Name, Node: n, Devices: map[string][]device.DeviceInfo{vendor: registered}}, pod)
	requests := device.PodDeviceRequests{{vendor: request}}
	var got int64
	allocs := testing.AllocsPerRun(5, func() {
		got = (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)
	})
	// Copying the whole node for each of the 64 replayed pods costs about 17k allocations.
	if got != 64 || allocs > 12000 {
		t.Fatalf("capacity = %d with %.0f allocations, want 64 with at most 12000", got, allocs)
	}
}

func initSuperpodNeuronTestDevices(t *testing.T) device.Devices {
	t.Helper()
	err := initTestDevices(t, &config.Config{
		AWSNeuronConfig: awsneuron.AWSNeuronConfig{
			ResourceCountName: "aws.amazon.com/neuron",
			ResourceCoreName:  "aws.amazon.com/neuroncore",
		},
	})
	assert.NilError(t, err)
	t.Cleanup(func() {
		resetSuperpodTestDevices(t)
	})
	backend := device.GetDevices()[awsneuron.AWSNeuronDevice]
	assert.Assert(t, backend != nil)
	return backend
}

func makeNeuronSuperpodNode(t *testing.T, backend device.Devices, name string, deviceCount, coreCount int64) *NodeUsage {
	t.Helper()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				util.SuperPodIDLabel:               "sp-neuron",
				"node.kubernetes.io/instance-type": "inf1.xlarge",
			},
		},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				"aws.amazon.com/neuron":     *resource.NewQuantity(deviceCount, resource.DecimalSI),
				"aws.amazon.com/neuroncore": *resource.NewQuantity(coreCount, resource.DecimalSI),
			},
			Allocatable: corev1.ResourceList{
				"aws.amazon.com/neuron":     *resource.NewQuantity(deviceCount, resource.DecimalSI),
				"aws.amazon.com/neuroncore": *resource.NewQuantity(coreCount, resource.DecimalSI),
			},
		},
	}
	infos, err := backend.GetNodeDevices(*node)
	assert.NilError(t, err)
	usage := &NodeUsage{
		Node:     node,
		NodeInfo: &device.NodeInfo{ID: name, Node: node},
	}
	for _, info := range infos {
		usage.Devices.DeviceLists = append(usage.Devices.DeviceLists, &policy.DeviceListsScore{
			Device: &device.DeviceUsage{
				ID:           info.ID,
				Index:        info.Index,
				Count:        info.Count,
				Totalmem:     info.Devmem,
				Totalcore:    info.Devcore,
				Type:         info.Type,
				Numa:         info.Numa,
				Health:       info.Health,
				CustomInfo:   info.CustomInfo,
				DeviceVendor: info.DeviceVendor,
			},
		})
	}
	return usage
}

func makeNeuronWholeDevicePod(name string, deviceCount int64) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       types.UID(name + "-uid"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "worker",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"aws.amazon.com/neuron": *resource.NewQuantity(deviceCount, resource.DecimalSI),
						},
					},
				},
			},
		},
	}
}

func snapshotNeuronUsage(usage *NodeUsage) []device.DeviceUsage {
	out := make([]device.DeviceUsage, len(usage.Devices.DeviceLists))
	for i, ds := range usage.Devices.DeviceLists {
		out[i] = *ds.Device.DeepCopy()
	}
	return out
}

func TestSuperpodNeuronWholeDeviceCapacity(t *testing.T) {
	backend := initSuperpodNeuronTestDevices(t)
	node := makeNeuronSuperpodNode(t, backend, "neuron-node-1", 1, 4)
	pod := makeNeuronWholeDevicePod("neuron-pod", 1)

	requests, err := device.Resourcereqs(pod)
	assert.NilError(t, err)
	assert.Equal(t, len(requests), 1)
	req := requests[0][awsneuron.AWSNeuronDevice]
	assert.Equal(t, int64(1), req.Nums)
	assert.Equal(t, int64(0), req.Coresreq)
	assert.Equal(t, int64(0), req.TotalCoresreq)

	// Verify real backend Fit + AddResourceUsage on a clone: 1st succeeds, 2nd fails.
	clonedDevices := []*device.DeviceUsage{node.Devices.DeviceLists[0].Device.DeepCopy()}
	fit1, devs1, reason1 := backend.Fit(clonedDevices, req, pod, node.NodeInfo, &device.PodDevices{})
	assert.Assert(t, fit1, "first whole-device Fit should succeed: %s", reason1)
	assert.Equal(t, 1, len(devs1[awsneuron.AWSNeuronDevice]))
	assert.NilError(t, backend.AddResourceUsage(pod, clonedDevices[0], &devs1[awsneuron.AWSNeuronDevice][0]))

	fit2, _, _ := backend.Fit(clonedDevices, req, pod, node.NodeInfo, &device.PodDevices{})
	assert.Assert(t, !fit2, "second whole-device Fit on the same device must fail")

	beforeUsage := snapshotNeuronUsage(node)
	beforePod := pod.DeepCopy()

	s := &Scheduler{}
	got := s.countFittingPods(node, pod, requests, math.MaxInt64)
	assert.Equal(t, int64(1), got, "1-device / 4-core Neuron node must fit exactly 1 whole-device pod, not 4")

	assert.DeepEqual(t, beforeUsage, snapshotNeuronUsage(node))
	assert.DeepEqual(t, beforePod, pod)
}

func TestSuperpodNeuronWholeDevicePartiallyOccupied(t *testing.T) {
	backend := initSuperpodNeuronTestDevices(t)
	node := makeNeuronSuperpodNode(t, backend, "neuron-node-partial", 1, 4)

	// Simulate an existing 1-core allocation on the device.
	existingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "existing-core-pod", Namespace: "default", UID: "existing-core-uid"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "c0",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"aws.amazon.com/neuroncore": *resource.NewQuantity(1, resource.DecimalSI)},
				},
			}},
		},
	}
	existingReqs, err := device.Resourcereqs(existingPod)
	assert.NilError(t, err)
	fitExisting, existingDevs, reason := backend.Fit(
		[]*device.DeviceUsage{node.Devices.DeviceLists[0].Device},
		existingReqs[0][awsneuron.AWSNeuronDevice],
		existingPod,
		node.NodeInfo,
		&device.PodDevices{},
	)
	assert.Assert(t, fitExisting, "%s", reason)
	assert.NilError(t, backend.AddResourceUsage(existingPod, node.Devices.DeviceLists[0].Device, &existingDevs[awsneuron.AWSNeuronDevice][0]))

	wholePod := makeNeuronWholeDevicePod("whole-pod", 1)
	wholeReqs, err := device.Resourcereqs(wholePod)
	assert.NilError(t, err)

	fitWhole, _, _ := backend.Fit(
		[]*device.DeviceUsage{node.Devices.DeviceLists[0].Device.DeepCopy()},
		wholeReqs[0][awsneuron.AWSNeuronDevice],
		wholePod,
		node.NodeInfo,
		&device.PodDevices{},
	)
	assert.Assert(t, !fitWhole, "whole-device Fit on partially occupied device must fail")

	beforeUsage := snapshotNeuronUsage(node)
	beforePod := wholePod.DeepCopy()

	s := &Scheduler{}
	got := s.countFittingPods(node, wholePod, wholeReqs, math.MaxInt64)
	assert.Equal(t, int64(0), got, "partially occupied Neuron device cannot fit any whole-device pod")

	assert.DeepEqual(t, beforeUsage, snapshotNeuronUsage(node))
	assert.DeepEqual(t, beforePod, wholePod)
}

func TestSuperpodNeuronWholeDeviceTwoDevices(t *testing.T) {
	backend := initSuperpodNeuronTestDevices(t)
	node := makeNeuronSuperpodNode(t, backend, "neuron-node-2", 2, 8)
	pod := makeNeuronWholeDevicePod("neuron-pod", 1)

	requests, err := device.Resourcereqs(pod)
	assert.NilError(t, err)

	s := &Scheduler{}
	got := s.countFittingPods(node, pod, requests, math.MaxInt64)
	assert.Equal(t, int64(2), got, "2-device / 8-core Neuron node must fit 2 whole-device pods, not 8")

	// Partially occupy device 0 (1 core); only device 1 remains free for a whole-device pod.
	err = backend.AddResourceUsage(pod, node.Devices.DeviceLists[0].Device, &device.ContainerDevice{
		Idx:       0,
		UUID:      node.Devices.DeviceLists[0].Device.ID,
		Type:      awsneuron.AWSNeuronDevice,
		Usedcores: 1,
	})
	assert.NilError(t, err)

	gotAfterPartial := s.countFittingPods(node, pod, requests, math.MaxInt64)
	assert.Equal(t, int64(1), gotAfterPartial, "2-device node with 1 partially occupied device must fit 1 whole-device pod")
}

func TestSuperpodNeuronWholeDeviceUnhealthyAlignment(t *testing.T) {
	backend := initSuperpodNeuronTestDevices(t)
	node := makeNeuronSuperpodNode(t, backend, "neuron-node-8", 8, 16)
	node.Devices.DeviceLists[0].Device.Health = false
	node.Devices.DeviceLists[4].Device.Health = false

	pod := makeNeuronWholeDevicePod("neuron-4dev-pod", 4)
	requests, err := device.Resourcereqs(pod)
	assert.NilError(t, err)

	fit, _, _ := backend.Fit(getNodeResources(*node, awsneuron.AWSNeuronDevice), requests[0][awsneuron.AWSNeuronDevice], pod, node.NodeInfo, &device.PodDevices{})
	assert.Assert(t, !fit, "real Fit must reject 4-device request when each aligned group has an unhealthy device")

	got := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)
	assert.Equal(t, int64(0), got, "capacity replay must preserve device positions so unhealthy devices break aligned 4-device groups")
}
