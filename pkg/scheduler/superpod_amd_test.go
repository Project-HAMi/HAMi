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
	"math"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func initAMDSuperpodTestDevices(t *testing.T, computeSharing bool) device.Devices {
	t.Helper()
	assert.NilError(t, initTestDevices(t, &config.Config{AMDGPUConfig: amd.AMDConfig{
		ResourceCountName:            "amd.com/gpu",
		ResourceMemoryName:           "amd.com/gpumem",
		ResourceMemoryPercentageName: "amd.com/gpumem-percentage",
		ResourceCoreName:             "amd.com/gpucores",
		ComputeSharing:               computeSharing,
	}}))
	return device.GetDevices()[amd.AMDDevice]
}

func amdSuperpodNode(t *testing.T, backend device.Devices, cards int, devcore, cuPerWGP int64) (*corev1.Node, *device.NodeInfo) {
	t.Helper()
	registration := "["
	for i := range cards {
		if i > 0 {
			registration += ","
		}
		registration += fmt.Sprintf(`{"id":"GPU-%d","index":%d,"count":10,"devmem":16000,"devcore":%d,"type":"AMDGPU","health":true,"custominfo":{"cuPerWGP":%d}}`, i, i, devcore, cuPerWGP)
	}
	node := makeNodeWithLabels("amd-node", map[string]string{util.SuperPodIDLabel: "sp"})
	node.Annotations = map[string]string{amd.RegisterAnnos: registration + "]"}
	node.Status.Allocatable = corev1.ResourceList{"amd.com/gpu": *resource.NewQuantity(int64(cards)*10, resource.DecimalSI)}
	infos, err := backend.GetNodeDevices(*node)
	assert.NilError(t, err)
	devices := make([]device.DeviceInfo, 0, len(infos))
	for _, info := range infos {
		devices = append(devices, *info)
	}
	return node, &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{amd.AMDDevice: devices}}
}

func amdPod(limits map[string]string) *corev1.Pod {
	list := corev1.ResourceList{}
	for name, value := range limits {
		list[corev1.ResourceName(name)] = resource.MustParse(value)
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "default", UID: "worker-uid"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "worker", Resources: corev1.ResourceRequirements{Limits: list}}}},
	}
}

// AMD GPUs register compute units while pods ask for a percentage of them.
func TestFilterSuperpodAcceptsAMDGPUWithFewComputeUnits(t *testing.T) {
	backend := initAMDSuperpodTestDevices(t, false)
	pod := amdPod(map[string]string{"amd.com/gpu": "1"})
	pod.Labels = map[string]string{util.TaskIDLabel: "task", util.SuperpodTotalRequestLabel: "2"}
	pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
	s := schedulerWithPods(t, pod)
	t.Cleanup(s.Stop)
	previousClient := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previousClient })
	s.superpodInformersSynced = true
	node, info := amdSuperpodNode(t, backend, 2, 32, 2)
	s.nodeLister = newTestNodeLister(t, node)
	s.addNode(node.Name, info)

	names := []string{node.Name}
	result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
	assert.NilError(t, err)
	assert.Assert(t, result.NodeNames != nil, "pod was not scheduled: %v", result.FailedNodes)
	assert.DeepEqual(t, *result.NodeNames, names)
}

// The estimate has to match the number of pods the AMD Fit places one by one.
func TestCountFittingPodsMatchesAMDFit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		devcore, wgp   int64
		computeSharing bool
		limits         map[string]string
		want           int64
	}{
		{name: "whole GPU below 100 CUs", devcore: 32, wgp: 2, limits: map[string]string{"amd.com/gpu": "1"}, want: 1},
		{name: "whole GPU above 100 CUs", devcore: 256, wgp: 1, limits: map[string]string{"amd.com/gpu": "1"}, want: 1},
		{name: "half the CUs", devcore: 256, wgp: 1, limits: map[string]string{"amd.com/gpu": "1", "amd.com/gpucores": "50", "amd.com/gpumem": "1000"}, want: 2},
		{name: "rounded up to whole WGPs", devcore: 32, wgp: 2, limits: map[string]string{"amd.com/gpu": "1", "amd.com/gpucores": "10", "amd.com/gpumem": "1000"}, want: 8},
		{name: "whole GPU with compute sharing", devcore: 32, wgp: 2, computeSharing: true, limits: map[string]string{"amd.com/gpu": "1"}, want: 1},
		{name: "memory slice with compute sharing", devcore: 32, wgp: 2, computeSharing: true, limits: map[string]string{"amd.com/gpu": "1", "amd.com/gpumem": "4000"}, want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := initAMDSuperpodTestDevices(t, tc.computeSharing)
			_, info := amdSuperpodNode(t, backend, 1, tc.devcore, tc.wgp)
			pod := amdPod(tc.limits)
			requests, err := device.Resourcereqs(pod)
			assert.NilError(t, err)
			node := buildNodeUsage(info, pod)
			got := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)

			card := node.Devices.DeviceLists[0].Device
			var placed int64
			for {
				ok, devs, _ := backend.Fit([]*device.DeviceUsage{card}, requests[0][amd.AMDDevice], pod, info, &device.PodDevices{})
				if !ok {
					break
				}
				assert.NilError(t, backend.AddResourceUsage(pod, card, &devs[amd.AMDDevice][0]))
				placed++
			}
			assert.Equal(t, placed, tc.want, "pods placed by Fit")
			assert.Equal(t, got, tc.want, "estimated pods")
		})
	}
}

// Each container books its own compute units, so an average over the pod is wrong.
func TestCountFittingPodsAMDMixedContainers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cores []string
		want  int64
	}{
		{name: "one container without cores", cores: []string{"", "1"}, want: 4},
		{name: "both containers with cores", cores: []string{"1", "1"}, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := initAMDSuperpodTestDevices(t, true)
			_, info := amdSuperpodNode(t, backend, 1, 32, 2)
			pod := amdPod(nil)
			pod.Spec.Containers = nil
			for i, cores := range tc.cores {
				limits := map[string]string{"amd.com/gpu": "1", "amd.com/gpumem": "1000"}
				if cores != "" {
					limits["amd.com/gpucores"] = cores
				}
				container := amdPod(limits).Spec.Containers[0]
				container.Name = fmt.Sprintf("c%d", i)
				pod.Spec.Containers = append(pod.Spec.Containers, container)
			}
			requests, err := device.Resourcereqs(pod)
			assert.NilError(t, err)
			node := buildNodeUsage(info, pod)
			card := node.Devices.DeviceLists[0].Device
			card.Used, card.Usedcores, card.Usedmem = 1, 24, 1000
			assert.Equal(t, (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64), tc.want)
		})
	}
}

func TestCountFittingPodsAMDRespectsCardAnnotations(t *testing.T) {
	backend := initAMDSuperpodTestDevices(t, false)
	_, info := amdSuperpodNode(t, backend, 2, 100, 1)
	info.Devices[amd.AMDDevice][0].Type = "AMD-MI210"
	info.Devices[amd.AMDDevice][1].Type = "AMD-MI300"

	for _, tc := range []struct {
		name        string
		annotations map[string]string
		want        int64
	}{
		{name: "unconstrained", want: 2},
		{name: "use-gputype selects one card", annotations: map[string]string{amd.AMDInUse: "MI300"}, want: 1},
		{name: "nouse-gpuuuid excludes one card", annotations: map[string]string{amd.AMDNoUseUUID: "GPU-0"}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := amdPod(map[string]string{"amd.com/gpu": "1"})
			pod.Annotations = tc.annotations
			requests, err := device.Resourcereqs(pod)
			assert.NilError(t, err)
			node := buildNodeUsage(info, pod)
			assert.Equal(t, (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64), tc.want)
		})
	}
}
