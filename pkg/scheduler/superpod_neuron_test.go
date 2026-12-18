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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/tecorigin"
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
