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
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/googletpu"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestFilterSuperpodRejectsCordonedCapacity(t *testing.T) {
	resetSuperpodTestDevices(t)
	pod := makeGPUPod("worker", "superpod-cordoned", "task", 1)
	pod.Labels[util.TaskIDLabel] = "task"
	pod.Labels[util.SuperpodTotalRequestLabel] = "4"
	pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
	pods := []*corev1.Pod{pod}
	for i := 1; i < 4; i++ {
		replica := pod.DeepCopy()
		replica.Name = fmt.Sprintf("worker-%d", i)
		replica.UID = types.UID(fmt.Sprintf("worker-%d-uid", i))
		pods = append(pods, replica)
	}
	s := schedulerWithPods(t, pods...)
	t.Cleanup(s.Stop)
	previousClient := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previousClient })
	s.superpodInformersSynced = true
	bad := makeNodeWithLabels("bad", map[string]string{util.SuperPodIDLabel: "bad-sp"})
	good := makeNodeWithLabels("good", map[string]string{util.SuperPodIDLabel: "good-sp"})
	bad.Annotations = map[string]string{nvidia.RegisterAnnos: `[{"id":"GPU-bad-0","count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true},{"id":"GPU-bad-1","index":1,"count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true}]`, common.DeviceCordonAnnotation: "GPU-bad-1"}
	good.Annotations = map[string]string{nvidia.RegisterAnnos: `[{"id":"GPU-good-0","count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true},{"id":"GPU-good-1","index":1,"count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true},{"id":"GPU-good-2","index":2,"count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true}]`}
	bad.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("20")}
	good.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("30")}
	s.nodeLister = newTestNodeLister(t, bad, good)
	backend := device.GetDevices()[nvidia.NvidiaGPUDevice]
	for _, node := range []*corev1.Node{bad, good} {
		infos, err := backend.GetNodeDevices(*node)
		assert.NilError(t, err)
		values := make([]device.DeviceInfo, 0, len(infos))
		for _, info := range infos {
			values = append(values, *info)
		}
		s.addNode(node.Name, &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: values}})
	}
	names := []string{bad.Name, good.Name}
	for _, replica := range pods {
		result, err := s.Filter(extenderv1.ExtenderArgs{Pod: replica, NodeNames: &names})
		assert.NilError(t, err)
		assert.Assert(t, result.NodeNames != nil, "replica %s was not scheduled: %v", replica.Name, result.FailedNodes)
		assert.DeepEqual(t, *result.NodeNames, []string{good.Name})
		replica.Spec.NodeName = good.Name
	}
}

func TestSuperpodCordonOnlyAppliesToSupportingBackends(t *testing.T) {
	for _, tc := range []struct {
		vendor string
		want   int64
	}{
		{nvidia.NvidiaGPUDevice, 0},
		{amd.AMDDevice, 0},
		{googletpu.GoogleTPUDevice, 0},
		{"other-vendor", 1},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			card := &device.DeviceUsage{ID: "device-0", Type: tc.vendor, DeviceVendor: tc.vendor, Count: 1, Health: true}
			node := &NodeUsage{Node: &corev1.Node{}, Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{{Device: card}}}}
			node.Node.Annotations = map[string]string{common.DeviceCordonAnnotation: card.ID}
			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{}}}}
			requests := device.PodDeviceRequests{{tc.vendor: {Type: tc.vendor, Nums: 1}}}
			assert.Equal(t, (&Scheduler{}).countFittingPods(node, pod, requests, 1), tc.want)
		})
	}
}
