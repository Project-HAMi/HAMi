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

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func initSuperpodNeuronTestDevices(t *testing.T) device.Devices {
	t.Helper()
	err := config.InitDevicesWithConfig(&config.Config{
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
