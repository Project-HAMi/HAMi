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
	"maps"
	"math"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

const (
	typeA100 = "NVIDIA A100-SXM4-80GB"
	typeH100 = "NVIDIA H100 80GB HBM3"
)

// Each of the 4 pods needs a whole H100. The small superpod has 4 GPUs, but not
// 4 H100s, so the task has to go to the large one.
func TestFilterSuperpodCountsOnlySelectedGPUs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		small       []string
		annotations map[string]string
	}{
		{"other card type", []string{typeA100, typeA100, typeA100, typeA100}, map[string]string{nvidia.GPUInUse: "H100"}},
		{"excluded card type", []string{typeA100, typeA100, typeA100, typeA100}, map[string]string{nvidia.GPUNoUse: "A100"}},
		{"half the cards match", []string{typeA100, typeA100, typeH100, typeH100}, map[string]string{nvidia.GPUInUse: "H100"}},
		{"excluded UUIDs", []string{typeH100, typeH100, typeH100, typeH100}, map[string]string{nvidia.GPUNoUseUUID: "GPU-small-0,GPU-small-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetSuperpodTestDevices(t)
			pods := make([]*corev1.Pod, 4)
			for i := range pods {
				pods[i] = makeGPUPod(fmt.Sprintf("worker-%d", i), "superpod-card-type", "task", 1)
				pods[i].Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(100, resource.DecimalSI)
				pods[i].Labels[util.TaskIDLabel] = "task"
				pods[i].Labels[util.SuperpodTotalRequestLabel] = "4"
				pods[i].Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
				maps.Copy(pods[i].Annotations, tc.annotations)
			}
			s := schedulerWithPods(t, pods...)
			t.Cleanup(s.Stop)
			previousClient := client.KubeClient
			client.KubeClient = s.kubeClient
			t.Cleanup(func() { client.KubeClient = previousClient })
			s.superpodInformersSynced = true

			var nodes []*corev1.Node
			for name, types := range map[string][]string{"small": tc.small, "large": {typeH100, typeH100, typeH100, typeH100, typeH100}} {
				node := makeNodeWithLabels(name, map[string]string{util.SuperPodIDLabel: name + "-sp"})
				infos := make([]device.DeviceInfo, len(types))
				for i, cardType := range types {
					infos[i] = makeGPUDeviceInfo(fmt.Sprintf("GPU-%s-%d", name, i), uint(i), 10)
					infos[i].Type = cardType
				}
				s.addNode(name, &device.NodeInfo{ID: name, Node: node, Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: infos}})
				nodes = append(nodes, node)
			}
			s.nodeLister = newTestNodeLister(t, nodes...)

			names := []string{"small", "large"}
			for _, pod := range pods {
				result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
				assert.NilError(t, err)
				assert.Assert(t, result.NodeNames != nil, "%s was not scheduled: %v", pod.Name, result.FailedNodes)
				assert.DeepEqual(t, *result.NodeNames, []string{"large"})
			}
		})
	}
}

// The replicas of one task can want different cards. A pod without devices does
// not make the cards of the others count.
func TestSuperpodCapacityOfMixedCardTypes(t *testing.T) {
	resetSuperpodTestDevices(t)
	worker := func(name, cardType string) *corev1.Pod {
		pod := makeGPUPod(name, "default", "task", 1)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(100, resource.DecimalSI)
		pod.Labels[util.TaskIDLabel] = "task"
		pod.Annotations = map[string]string{nvidia.GPUInUse: cardType}
		return pod
	}
	launcher := worker("launcher", "")
	launcher.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
	bound := worker("bound", "A100")
	bound.Spec.NodeName = "n1"
	first := worker("first", "H100")

	for _, tc := range []struct {
		name     string
		siblings []*corev1.Pod
		want     int64
	}{
		{"same card type", []*corev1.Pod{worker("second", "H100")}, 2},
		{"other card type", []*corev1.Pod{worker("second", "A100")}, 4},
		{"no devices", []*corev1.Pod{launcher}, 2},
		{"already bound", []*corev1.Pod{bound}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.podLister = newTestPodLister(t, append(tc.siblings, first)...)
			infos := make([]device.DeviceInfo, 4)
			for i, cardType := range []string{typeH100, typeH100, typeA100, typeA100} {
				infos[i] = makeGPUDeviceInfo(fmt.Sprintf("GPU-%d", i), uint(i), 10)
				infos[i].Type = cardType
			}
			s.addNode("n1", &device.NodeInfo{
				ID: "n1", Node: makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"}),
				Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: infos},
			})
			capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp": {}}, first)
			assert.NilError(t, err)
			assert.Equal(t, capacities["sp"], tc.want)
		})
	}
}

// The estimate has to refuse the cards that Fit refuses by the pod's annotations.
func TestCountFittingPodsFollowsDeviceAnnotations(t *testing.T) {
	initPlacedRequestDevices(t)
	for _, tc := range []struct {
		name        string
		vendor      string
		resource    string
		annotations map[string]string
		want        bool
	}{
		{"no annotation", nvidia.NvidiaGPUDevice, "hami.io/gpu", nil, true},
		{"wanted type", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUInUse: "H100"}, true},
		{"other type", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUInUse: "A100"}, false},
		{"excluded type", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUNoUse: "H100"}, false},
		{"wanted UUID", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUUseUUID: "card-0"}, true},
		{"other UUID", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUUseUUID: "card-1"}, false},
		{"other mode", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.AllocateMode: nvidia.MigMode}, false},
		{"Ascend", "Ascend910B", "huawei.com/Ascend910B", nil, true},
		{"Ascend wanted UUID", "Ascend910B", "huawei.com/Ascend910B", map[string]string{"hami.io/use-Ascend910B-uuid": "card-0"}, true},
		{"Ascend excluded UUID", "Ascend910B", "huawei.com/Ascend910B", map[string]string{"hami.io/no-use-Ascend910B-uuid": "card-0"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cardType := tc.vendor
			if tc.vendor == nvidia.NvidiaGPUDevice {
				cardType = typeH100
			}
			card := &device.DeviceUsage{
				ID: "card-0", Type: cardType, DeviceVendor: tc.vendor, Mode: nvidia.HamiCoreMode,
				Count: 1, Totalmem: 65536, Totalcore: 100, Health: true,
			}
			node := makeNodeUsageMultiDevices("n1", nil, []*device.DeviceUsage{card})
			pod := podRequesting(tc.resource, "", tc.annotations)
			requests, err := device.Resourcereqs(pod)
			assert.NilError(t, err)

			fit, _, reason := device.GetDevices()[tc.vendor].Fit([]*device.DeviceUsage{card}, requests[0][tc.vendor], pod, node.NodeInfo, &device.PodDevices{})
			assert.Equal(t, fit, tc.want, reason)
			got := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)
			assert.Equal(t, got > 0, tc.want)
		})
	}
}
