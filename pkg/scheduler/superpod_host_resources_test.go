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

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// The superpod capacity counts every host resource a worker requests, not only
// CPU, memory and ephemeral storage. Hugepages and extended resources such as
// RDMA devices bound how many workers a node takes just the same.
func TestFilterSuperpodOtherHostResources(t *testing.T) {
	for _, tt := range []struct {
		name     string
		resource corev1.ResourceName
		node     string
		resident string
		worker   string
	}{
		{name: "hugepages", resource: corev1.ResourceName("hugepages-2Mi"), node: "4Gi", resident: "2Gi", worker: "2Gi"},
		{name: "extended resource", resource: corev1.ResourceName("rdma/hca"), node: "2", resident: "1", worker: "1"},
		{name: "extended resource in the domain of a backend", resource: corev1.ResourceName("hami.io/hca"), node: "2", resident: "1", worker: "1"},
		{name: "extended resource the node lacks", resource: corev1.ResourceName("rdma/hca"), worker: "1"},
		{name: "hugepages the node lacks", resource: corev1.ResourceName("hugepages-1Gi"), worker: "1Gi"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetSuperpodTestDevices(t)
			pod := makeGPUPod("worker", "default", "task", 1)
			pod.Labels[util.TaskIDLabel] = "task"
			pod.Labels[util.SuperpodTotalRequestLabel] = "2"
			pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
			node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"})
			node.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("20")}
			resident := makeGPUPod("resident", "default", "", 1)
			if tt.node != "" {
				// The resident leaves room for one worker only.
				node.Status.Allocatable[tt.resource] = resource.MustParse(tt.node)
				resident.Spec.Containers[0].Resources.Requests = corev1.ResourceList{tt.resource: resource.MustParse(tt.resident)}
				resident.Spec.Containers[0].Resources.Limits[tt.resource] = resource.MustParse(tt.resident)
			}
			pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{tt.resource: resource.MustParse(tt.worker)}
			pod.Spec.Containers[0].Resources.Limits[tt.resource] = resource.MustParse(tt.worker)

			s := schedulerWithPods(t, pod, resident)
			t.Cleanup(s.Stop)
			previous := client.KubeClient
			client.KubeClient = s.kubeClient
			t.Cleanup(func() { client.KubeClient = previous })
			s.superpodInformersSynced = true
			s.nodeLister = newTestNodeLister(t, node)
			s.addNode(node.Name, &device.NodeInfo{
				ID: node.Name, Node: node,
				Devices: map[string][]device.DeviceInfo{
					nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("gpu0", 0, 10), makeGPUDeviceInfo("gpu1", 1, 10)},
				},
			})
			names := []string{node.Name}
			first, err := s.Filter(extenderv1.ExtenderArgs{Pod: resident, NodeNames: &names})
			assert.NilError(t, err)
			reservation, ok := s.podManager.GetPod(resident)
			assert.Assert(t, ok, "resident was not reserved: %v", first.FailedNodes)
			assert.Equal(t, reservation.NodeID, node.Name)

			result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
			assert.NilError(t, err)
			assert.Equal(t, singleNodeReason(common.SuperpodInsufficientCapacity), result.FailedNodes[node.Name])
			assert.Assert(t, result.NodeNames == nil || len(*result.NodeNames) == 0)
		})
	}
}

// HAMi's own device resources are counted by the device fit. A node that lists
// them, as with capacity reporting, is not capped by those numbers as well:
// under cgroup time-slicing the listed cores are not reserved at all.
func TestFilterSuperpodLeavesDeviceResourcesToTheDevices(t *testing.T) {
	resetSuperpodTestDevices(t)
	pod := makeGPUPod("worker", "default", "task", 1)
	pod.Labels[util.TaskIDLabel] = "task"
	pod.Labels[util.SuperpodTotalRequestLabel] = "2"
	pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
	// The API server copies the limits of extended resources to the requests.
	pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem-percentage"] = resource.MustParse("10")
	pod.Spec.Containers[0].Resources.Requests = pod.Spec.Containers[0].Resources.Limits.DeepCopy()
	node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"})
	// Each number alone has room for one worker of 30 cores and 1000 MiB.
	node.Status.Allocatable = corev1.ResourceList{
		"hami.io/gpu":      resource.MustParse("20"),
		"hami.io/gpucores": resource.MustParse("50"),
		"hami.io/gpumem":   resource.MustParse("1500"),
	}

	s := schedulerWithPods(t, pod)
	t.Cleanup(s.Stop)
	previous := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previous })
	s.superpodInformersSynced = true
	s.nodeLister = newTestNodeLister(t, node)
	s.addNode(node.Name, &device.NodeInfo{
		ID: node.Name, Node: node,
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("gpu0", 0, 10), makeGPUDeviceInfo("gpu1", 1, 10)},
		},
	})
	names := []string{node.Name}
	result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
	assert.NilError(t, err)
	assert.Equal(t, "", result.FailedNodes[node.Name])
	assert.Assert(t, result.NodeNames != nil && len(*result.NodeNames) == 1)
}
