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

package awsneuron

import (
	"maps"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestInitContainerCoreMaskAccounting(t *testing.T) {
	oldDevices, oldSupport := device.DevicesMap, maps.Clone(device.SupportDevices)
	t.Cleanup(func() { device.DevicesMap, device.SupportDevices = oldDevices, oldSupport })
	device.DevicesMap = map[string]device.Devices{AWSNeuronDevice: InitAWSNeuronDevice(AWSNeuronConfig{
		ResourceCountName: "aws.amazon.com/neuron", ResourceCoreName: "aws.amazon.com/neuroncore",
	})}
	always := corev1.ContainerRestartPolicyAlways
	for _, tc := range []struct {
		name     string
		init     []corev1.Container
		masks    []int64
		reserved int64
	}{
		{name: "disjoint init and app", init: []corev1.Container{{}}, masks: []int64{0b1100, 0b0001}, reserved: 0b1101},
		{name: "overlapping init and app", init: []corev1.Container{{}}, masks: []int64{0b0011, 0b0001}, reserved: 0b0011},
		{name: "sequential inits reuse cores", init: []corev1.Container{{}, {}}, masks: []int64{0b0011, 0b0011, 0b0001}, reserved: 0b0011},
		{name: "sidecar before init", init: []corev1.Container{{RestartPolicy: &always}, {}}, masks: []int64{0b0001, 0b1100, 0b0010}, reserved: 0b1111},
		{name: "sidecar after init reuses core", init: []corev1.Container{{}, {RestartPolicy: &always}}, masks: []int64{0b0011, 0b0001, 0b0010}, reserved: 0b0011},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: tc.init, Containers: []corev1.Container{{}}}}
			rows := make(device.PodSingleDevice, len(tc.masks))
			for i, mask := range tc.masks {
				rows[i] = device.ContainerDevices{{UUID: "neuron-0", Type: AWSNeuronDevice, Usedcores: mask}}
			}
			raw := device.PodDevices{AWSNeuronDevice: rows}
			original := raw.DeepCopy()
			collapsed := device.CollapseInitContainerUsage(pod, raw)[AWSNeuronDevice]
			assert.Equal(t, collapsed[0][0].Usedcores, tc.reserved)
			assert.DeepEqual(t, raw, original)
		})
	}
}

// A whole-device request must reserve every core exposed by the selected
// device, so no core request can share it afterwards.

func Test_GenerateResourceRequests_WholeDeviceDefersCoreCountToFit(t *testing.T) {
	dev := &AWSNeuronDevices{
		resourceCountName: "aws.amazon.com/neuron",
		resourceCoreName:  "aws.amazon.com/neuroncore",
	}
	ctr := &corev1.Container{
		Name: "ctr",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"aws.amazon.com/neuron": resource.MustParse("1"),
			},
		},
	}
	req, err := dev.GenerateResourceRequests(ctr)
	assert.NilError(t, err)
	assert.Equal(t, req.Coresreq, int64(0))
}

func Test_GetNodeDevices_RegistersFourCoreInferentia1Mask(t *testing.T) {
	dev := InitAWSNeuronDevice(AWSNeuronConfig{
		ResourceCountName: "aws.amazon.com/neuron",
		ResourceCoreName:  "aws.amazon.com/neuroncore",
	})
	node := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "inf1-node",
			Labels: map[string]string{"node.kubernetes.io/instance-type": "inf1.6xlarge"},
		},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				"aws.amazon.com/neuron":     resource.MustParse("4"),
				"aws.amazon.com/neuroncore": resource.MustParse("16"),
			},
		},
	}
	devices, err := dev.GetNodeDevices(node)
	assert.NilError(t, err)
	assert.Equal(t, len(devices), 4)
	assert.Equal(t, devices[0].Devcore, int64(15))
}

func Test_Fit_WholeDeviceNotShared(t *testing.T) {
	dev := &AWSNeuronDevices{
		resourceCountName: "aws.amazon.com/neuron",
		resourceCoreName:  "aws.amazon.com/neuroncore",
	}
	du := &device.DeviceUsage{
		ID:        "node-AWSNeuron-0",
		Index:     0,
		Count:     4,
		Totalcore: 15,
		Type:      AWSNeuronDevice,
		Health:    true,
		CustomInfo: map[string]any{
			AWSNodeType:             "inf1.6xlarge",
			AWSCoresPerNeuronDevice: int64(4),
		},
	}
	podA := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "default", Annotations: map[string]string{}}}
	wholeDevice, err := dev.GenerateResourceRequests(&corev1.Container{
		Name: "ctr",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"aws.amazon.com/neuron": resource.MustParse("1")},
		},
	})
	assert.NilError(t, err)
	fit, tmp, reason := dev.Fit([]*device.DeviceUsage{du}, wholeDevice, podA, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true, reason)
	cd := tmp[AWSNeuronDevice][0]
	assert.NilError(t, dev.AddResourceUsage(podA, du, &cd))

	podB := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "default", Annotations: map[string]string{}}}
	coreReq := device.ContainerDeviceRequest{Nums: 1, Type: AWSNeuronDevice, Coresreq: 2}
	fitB, _, _ := dev.Fit([]*device.DeviceUsage{du}, coreReq, podB, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fitB, false)
}

func Test_Fit_FourCoreRequestNeedsEnoughDeviceCapacity(t *testing.T) {
	dev := InitAWSNeuronDevice(AWSNeuronConfig{
		ResourceCountName: "aws.amazon.com/neuron",
		ResourceCoreName:  "aws.amazon.com/neuroncore",
	})
	request, err := dev.GenerateResourceRequests(&corev1.Container{
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"aws.amazon.com/neuroncore": resource.MustParse("4"),
		}},
	})
	assert.NilError(t, err)
	assert.Equal(t, request.TotalCoresreq, int64(4))

	inf1Devices, err := dev.GetNodeDevices(newNeuronNode("inf1", "inf1.6xlarge", 1, 4))
	assert.NilError(t, err)
	inf1Usage := &device.DeviceUsage{
		ID:         inf1Devices[0].ID,
		Index:      inf1Devices[0].Index,
		Count:      inf1Devices[0].Count,
		Totalcore:  inf1Devices[0].Devcore,
		Type:       inf1Devices[0].Type,
		Health:     true,
		CustomInfo: inf1Devices[0].CustomInfo,
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "four-core", Namespace: "default", Annotations: map[string]string{}}}
	fit, allocations, reason := dev.Fit([]*device.DeviceUsage{inf1Usage}, request, pod, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true, reason)
	assert.Equal(t, allocations[AWSNeuronDevice][0].Usedcores, int64(15))

	inf2Devices, err := dev.GetNodeDevices(newNeuronNode("inf2", "inf2.8xlarge", 1, 2))
	assert.NilError(t, err)
	inf2Usage := &device.DeviceUsage{
		ID:         inf2Devices[0].ID,
		Index:      inf2Devices[0].Index,
		Count:      inf2Devices[0].Count,
		Totalcore:  inf2Devices[0].Devcore,
		Type:       inf2Devices[0].Type,
		Health:     true,
		CustomInfo: inf2Devices[0].CustomInfo,
	}
	fit, _, _ = dev.Fit([]*device.DeviceUsage{inf2Usage}, request, pod, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
}

func Test_Fit_SharedCoresAreDistinctAndReplayable(t *testing.T) {
	dev := newNeuronBackend()
	registered, err := dev.GetNodeDevices(newNeuronNode("inf1", "inf1.6xlarge", 1, 4))
	assert.NilError(t, err)
	usage := &device.DeviceUsage{
		ID: registered[0].ID, Index: registered[0].Index,
		Count: registered[0].Count, Totalcore: registered[0].Devcore,
		Type: registered[0].Type, Health: true,
		CustomInfo: maps.Clone(registered[0].CustomInfo),
	}
	replayed := usage.DeepCopy()
	request, err := dev.GenerateResourceRequests(&corev1.Container{Resources: corev1.ResourceRequirements{
		Limits: corev1.ResourceList{"aws.amazon.com/neuroncore": resource.MustParse("1")},
	}})
	assert.NilError(t, err)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
	for _, wantMask := range []int64{1, 2, 4, 8} {
		fit, allocations, reason := dev.Fit([]*device.DeviceUsage{usage}, request, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, fit, true, reason)
		allocation := allocations[AWSNeuronDevice][0]
		assert.Equal(t, allocation.Usedcores, wantMask)
		assert.Equal(t, allocation.CustomInfo[AWSUsageInfo], int(wantMask))
		assert.NilError(t, dev.AddResourceUsage(pod, usage, &allocation))
		replayedAllocation := allocation
		replayedAllocation.CustomInfo = nil // Encoded Pod allocations do not retain CustomInfo.
		assert.NilError(t, dev.AddResourceUsage(pod, replayed, &replayedAllocation))
		assert.Equal(t, usage.Usedcores, replayed.Usedcores)
		assert.Equal(t, usage.CustomInfo[AWSUsageInfo], int(usage.Usedcores))
	}
	assert.Equal(t, usage.Usedcores, int64(15))
	fit, _, _ := dev.Fit([]*device.DeviceUsage{usage}, request, pod, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
}

func Test_Fit_NeuronCoreRequestRequiresContiguousRange(t *testing.T) {
	dev := newNeuronBackend()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"aws.amazon.com/neuroncore": resource.MustParse("2"),
			}},
		}}},
	}
	request, err := dev.GenerateResourceRequests(&pod.Spec.Containers[0])
	assert.NilError(t, err)

	for _, test := range []struct {
		name     string
		used     int64
		fit      bool
		wantMask int64
		wantIDs  string
	}{
		// Core 1 is occupied. Cores 0 and 2 are free but cannot be combined;
		// Fit must choose the later contiguous range, 2-3.
		{name: "uses later contiguous range", used: 2, fit: true, wantMask: 12, wantIDs: "2,3"},
		{name: "rejects fragmented free cores", used: 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			usage := &device.DeviceUsage{
				ID: "neuron-0", Index: 0, Count: 4, Totalcore: 15,
				Usedcores: test.used, Type: AWSNeuronDevice, Health: true,
				CustomInfo: map[string]any{AWSCoresPerNeuronDevice: int64(4)},
			}
			fit, allocations, reason := dev.Fit([]*device.DeviceUsage{usage}, request, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, fit, test.fit, reason)
			if !test.fit {
				return
			}
			assert.Equal(t, allocations[AWSNeuronDevice][0].Usedcores, test.wantMask)
			annotations := map[string]string{util.AssignedNodeAnnotations: "inf1"}
			dev.PatchAnnotations(pod, &annotations, device.PodDevices{
				AWSNeuronDevice: device.PodSingleDevice{allocations[AWSNeuronDevice]},
			})
			assert.Equal(t, annotations[AWSNeuronAssignedIndex], test.wantIDs)
		})
	}
}

func Test_Fit_MultiDeviceCoreRequestUsesNodeGeometry(t *testing.T) {
	tests := []struct {
		name      string
		coresEach int64
		requested string
		wantMasks []int64
	}{
		{name: "four cores on two-core devices", coresEach: 2, requested: "4", wantMasks: []int64{3, 3}},
		{name: "six cores on two-core devices", coresEach: 2, requested: "6", wantMasks: []int64{3, 3, 3}},
		{name: "six cores on four-core devices", coresEach: 4, requested: "6", wantMasks: []int64{15, 3}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := newNeuronBackend()
			count := int64(len(test.wantMasks))
			registered, err := dev.GetNodeDevices(newNeuronNode("node", "inf2.8xlarge", count, count*test.coresEach))
			assert.NilError(t, err)
			usages := make([]*device.DeviceUsage, len(registered))
			for i, info := range registered {
				usages[i] = &device.DeviceUsage{
					ID: info.ID, Index: info.Index, Count: info.Count,
					Totalcore: info.Devcore, Type: info.Type, Health: true,
					CustomInfo: maps.Clone(info.CustomInfo),
				}
			}
			request, err := dev.GenerateResourceRequests(&corev1.Container{Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{"aws.amazon.com/neuroncore": resource.MustParse(test.requested)},
			}})
			assert.NilError(t, err)
			assert.Equal(t, request.Nums, int64(1))
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
			fit, allocations, reason := dev.Fit(usages, request, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, fit, true, reason)
			assert.Equal(t, len(allocations[AWSNeuronDevice]), len(test.wantMasks))
			for i, want := range test.wantMasks {
				assert.Equal(t, allocations[AWSNeuronDevice][i].Usedcores, want)
			}
		})
	}
}

func Test_PatchAnnotations_EmitsAllInferentia1CoreIndexes(t *testing.T) {
	dev := InitAWSNeuronDevice(AWSNeuronConfig{
		ResourceCountName: "aws.amazon.com/neuron",
		ResourceCoreName:  "aws.amazon.com/neuroncore",
	})
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"aws.amazon.com/neuroncore": resource.MustParse("4"),
		}},
	}}}}
	annotations := map[string]string{util.AssignedNodeAnnotations: "inf1"}
	dev.PatchAnnotations(pod, &annotations, device.PodDevices{
		AWSNeuronDevice: device.PodSingleDevice{device.ContainerDevices{{
			Idx:       1,
			Usedcores: 15,
			CustomInfo: map[string]any{
				AWSCoresPerNeuronDevice: int64(4),
			},
		}}},
	})
	assert.Equal(t, annotations[AWSNeuronAssignedIndex], "4,5,6,7")
}

func Test_Fit_MultiDeviceAllocationRespectsUUIDConstraints(t *testing.T) {
	tests := []struct {
		name         string
		annotations  map[string]string
		wantFit      bool
		wantUUIDs    []string
		wantExcluded string
		wantReasons  []string
	}{
		{
			name: "respects UUID inclusion",
			annotations: map[string]string{
				AWSNeuronUseUUID: "node1-AWSNeuron-2,node1-AWSNeuron-3",
			},
			wantFit:   true,
			wantUUIDs: []string{"node1-AWSNeuron-2", "node1-AWSNeuron-3"},
		},
		{
			name: "respects UUID exclusion",
			annotations: map[string]string{
				AWSNeuronNoUseUUID: "node1-AWSNeuron-0",
			},
			wantFit:      true,
			wantExcluded: "node1-AWSNeuron-0",
		},
		{
			name: "fails when insufficient matching UUIDs",
			annotations: map[string]string{
				AWSNeuronUseUUID: "node1-AWSNeuron-0",
			},
			wantFit:     false,
			wantReasons: []string{common.CardUUIDMismatch, common.NumaNotFit},
		},
		{
			name: "fails when included devices are non-contiguous",
			annotations: map[string]string{
				AWSNeuronUseUUID: "node1-AWSNeuron-0,node1-AWSNeuron-2",
			},
			wantFit:     false,
			wantReasons: []string{common.CardUUIDMismatch, common.NumaNotFit},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := newNeuronBackend()
			registered, err := dev.GetNodeDevices(newNeuronNode("node1", "inf1.6xlarge", 4, 16))
			assert.NilError(t, err)

			usages := make([]*device.DeviceUsage, len(registered))
			for i, info := range registered {
				usages[i] = &device.DeviceUsage{
					ID: info.ID, Index: info.Index, Count: info.Count,
					Totalcore: info.Devcore, Type: info.Type, Health: true,
					CustomInfo: maps.Clone(info.CustomInfo),
				}
			}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "pod-uuid-test",
					Annotations: tt.annotations,
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
						"aws.amazon.com/neuron": resource.MustParse("2"),
					}},
				}}},
			}
			req, err := dev.GenerateResourceRequests(&pod.Spec.Containers[0])
			assert.NilError(t, err)

			fit, allocations, reason := dev.Fit(usages, req, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, fit, tt.wantFit, reason)
			if tt.wantFit {
				allocatedDevs := allocations[AWSNeuronDevice]
				assert.Equal(t, len(allocatedDevs), 2)
				if len(tt.wantUUIDs) > 0 {
					for i, want := range tt.wantUUIDs {
						assert.Equal(t, allocatedDevs[i].UUID, want)
					}
				}
				if tt.wantExcluded != "" {
					for _, allocated := range allocatedDevs {
						assert.Assert(t, allocated.UUID != tt.wantExcluded, "excluded device was allocated")
					}
				}
			} else {
				for _, r := range tt.wantReasons {
					assert.Assert(t, strings.Contains(reason, r), "expected %s in reason: %s", r, reason)
				}
			}
		})
	}
}

type deviceUsageState struct {
	used      int64
	usedcores int64
}

func Test_Fit_MultiDevice(t *testing.T) {
	dev := newNeuronBackend()
	tests := []struct {
		name         string
		devices      []deviceUsageState
		resourceName string
		quantity     string
		annotations  map[string]string
		wantFit      bool
		wantMasks    []int64
		wantAssigned string
		wantReason   string
	}{
		{
			name: "permits partially occupied final device",
			devices: []deviceUsageState{
				{used: 0, usedcores: 0},
				{used: 1, usedcores: 8},
			},
			resourceName: "aws.amazon.com/neuroncore",
			quantity:     "5",
			wantFit:      true,
			wantMasks:    []int64{15, 1},
			wantAssigned: "0,1,2,3,4",
		},
		{
			name: "permits partially occupied first device",
			devices: []deviceUsageState{
				{used: 1, usedcores: 3},
				{used: 0, usedcores: 0},
			},
			resourceName: "aws.amazon.com/neuroncore",
			quantity:     "5",
			wantFit:      true,
			wantMasks:    []int64{12, 7},
			wantAssigned: "2,3,4,5,6",
		},
		{
			name: "retries with nums+1 when first device is partial",
			devices: []deviceUsageState{
				{used: 1, usedcores: 7},
				{used: 0, usedcores: 0},
				{used: 1, usedcores: 14},
			},
			resourceName: "aws.amazon.com/neuroncore",
			quantity:     "6",
			wantFit:      true,
			wantMasks:    []int64{8, 15, 1},
			wantAssigned: "3,4,5,6,7,8",
		},
		{
			name: "rejects first device occupied top core",
			devices: []deviceUsageState{
				{used: 1, usedcores: 8},
				{used: 0, usedcores: 0},
			},
			resourceName: "aws.amazon.com/neuroncore",
			quantity:     "5",
			wantFit:      false,
		},
		{
			name: "rejects non-contiguous boundary",
			devices: []deviceUsageState{
				{used: 0, usedcores: 0},
				{used: 1, usedcores: 1},
			},
			resourceName: "aws.amazon.com/neuroncore",
			quantity:     "5",
			wantFit:      false,
		},
		{
			name: "rejects partially occupied intermediate device",
			devices: []deviceUsageState{
				{used: 0, usedcores: 0},
				{used: 1, usedcores: 8},
				{used: 0, usedcores: 0},
			},
			resourceName: "aws.amazon.com/neuroncore",
			quantity:     "10",
			wantFit:      false,
		},
		{
			name: "honors mutex policy",
			devices: []deviceUsageState{
				{used: 0, usedcores: 0},
				{used: 1, usedcores: 8},
			},
			resourceName: "aws.amazon.com/neuroncore",
			quantity:     "5",
			annotations:  map[string]string{"hami.io/gpu-scheduler-policy": "mutex"},
			wantFit:      false,
			wantReason:   common.NumaNotFit,
		},
		{
			name: "multi-device whole device request rejects partially occupied device",
			devices: []deviceUsageState{
				{used: 0, usedcores: 0},
				{used: 1, usedcores: 8},
			},
			resourceName: "aws.amazon.com/neuron",
			quantity:     "2",
			wantFit:      false,
			wantReason:   common.NumaNotFit,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			numDevices := int64(len(tt.devices))
			registered, err := dev.GetNodeDevices(newNeuronNode("inf1-node", "inf1.6xlarge", numDevices, numDevices*4))
			assert.NilError(t, err)

			usages := make([]*device.DeviceUsage, len(registered))
			for i, r := range registered {
				usages[i] = &device.DeviceUsage{
					ID:         r.ID,
					Index:      r.Index,
					Count:      r.Count,
					Totalcore:  r.Devcore,
					Used:       tt.devices[i].used,
					Usedcores:  tt.devices[i].usedcores,
					Type:       r.Type,
					Health:     true,
					CustomInfo: maps.Clone(r.CustomInfo),
				}
			}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "workload",
					Namespace:   "default",
					Annotations: tt.annotations,
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
						corev1.ResourceName(tt.resourceName): resource.MustParse(tt.quantity),
					}},
				}}},
			}
			req, err := dev.GenerateResourceRequests(&pod.Spec.Containers[0])
			assert.NilError(t, err)

			fit, allocations, reason := dev.Fit(usages, req, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, fit, tt.wantFit, reason)
			if !tt.wantFit {
				if tt.wantReason != "" {
					assert.Assert(t, strings.Contains(reason, tt.wantReason), "expected %s in reason: %s", tt.wantReason, reason)
				}
				return
			}

			assert.Equal(t, len(allocations[AWSNeuronDevice]), len(tt.wantMasks))
			for i, wantMask := range tt.wantMasks {
				assert.Equal(t, allocations[AWSNeuronDevice][i].Usedcores, wantMask)
			}

			if tt.wantAssigned != "" {
				annotations := map[string]string{util.AssignedNodeAnnotations: "inf1-node"}
				dev.PatchAnnotations(pod, &annotations, device.PodDevices{
					AWSNeuronDevice: device.PodSingleDevice{allocations[AWSNeuronDevice]},
				})
				assert.Equal(t, annotations[AWSNeuronAssignedIndex], tt.wantAssigned)
			}
		})
	}
}

func TestInitContainerMultipleAllocationsPreserveCoreMasks(t *testing.T) {
	oldDevices, oldSupport := device.DevicesMap, maps.Clone(device.SupportDevices)
	t.Cleanup(func() { device.DevicesMap, device.SupportDevices = oldDevices, oldSupport })
	device.DevicesMap = map[string]device.Devices{AWSNeuronDevice: InitAWSNeuronDevice(AWSNeuronConfig{
		ResourceCountName: "aws.amazon.com/neuron", ResourceCoreName: "aws.amazon.com/neuroncore",
	})}
	pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{{}, {}}, Containers: []corev1.Container{{}}}}
	raw := device.PodDevices{AWSNeuronDevice: {
		{{UUID: "neuron-0", Type: AWSNeuronDevice, Usedcores: 0b0011}, {UUID: "neuron-0", Type: AWSNeuronDevice, Usedcores: 0b0110}},
		{{UUID: "neuron-0", Type: AWSNeuronDevice, Usedcores: 0b1000}},
		{{UUID: "neuron-0", Type: AWSNeuronDevice, Usedcores: 0b0001}},
	}}
	got := device.CollapseInitContainerUsage(pod, raw)[AWSNeuronDevice][0][0]
	assert.Equal(t, got.Usedcores, int64(0b1111))
	assert.Equal(t, got.Slots, int64(2))
}

func TestFitWholeCoreMutexReportsConflict(t *testing.T) {
	for _, tc := range []struct {
		name        string
		annotations map[string]string
		wantCounts  map[string]int
		wantAbsent  []string
	}{
		{
			name: "used device under mutex reports ExclusiveDeviceAllocateConflict",
			annotations: map[string]string{
				util.GPUSchedulerPolicyAnnotationKey: util.GPUSchedulerPolicyMutex.String(),
			},
			wantCounts: map[string]int{
				common.ExclusiveDeviceAllocateConflict: 1,
				common.NumaNotFit:                      1,
			},
		},
		{
			name: "uuid-excluded used device does not double-count ExclusiveDeviceAllocateConflict",
			annotations: map[string]string{
				util.GPUSchedulerPolicyAnnotationKey: util.GPUSchedulerPolicyMutex.String(),
				AWSNeuronNoUseUUID:                   "node1-AWSNeuron-0",
			},
			wantCounts: map[string]int{
				common.CardUUIDMismatch: 1,
				common.NumaNotFit:       1,
			},
			wantAbsent: []string{common.ExclusiveDeviceAllocateConflict},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev := newNeuronBackend()
			registered, err := dev.GetNodeDevices(newNeuronNode("node1", "inf1.6xlarge", 4, 16))
			assert.NilError(t, err)

			usages := make([]*device.DeviceUsage, len(registered))
			for i, info := range registered {
				usages[i] = &device.DeviceUsage{
					ID: info.ID, Index: info.Index, Count: info.Count,
					Totalcore: info.Devcore, Type: info.Type, Health: true,
					CustomInfo: maps.Clone(info.CustomInfo),
				}
			}
			usages[0].Used = 1

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "pod-mutex-test",
					Annotations: tc.annotations,
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
						"aws.amazon.com/neuron": resource.MustParse("4"),
					}},
				}}},
			}
			req, err := dev.GenerateResourceRequests(&pod.Spec.Containers[0])
			assert.NilError(t, err)

			fit, _, reason := dev.Fit(usages, req, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Assert(t, !fit)
			parsed := common.ParseReason(reason)
			for key, want := range tc.wantCounts {
				assert.Equal(t, want, parsed[key], "unexpected %s count in reason %q", key, reason)
			}
			for _, key := range tc.wantAbsent {
				assert.Equal(t, 0, parsed[key], "did not expect %s in reason %q", key, reason)
			}
		})
	}
}
