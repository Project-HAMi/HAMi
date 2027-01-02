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
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func testA100MigProfiles() []device.MigProfile {
	return []device.MigProfile{
		{
			Name: "1g.10gb", MemoryMB: 10240, Core: 14, SliceCount: 1,
			Placements: []device.MigPlacement{
				{Start: 0, Size: 1}, {Start: 1, Size: 1}, {Start: 2, Size: 1},
				{Start: 3, Size: 1}, {Start: 4, Size: 1}, {Start: 5, Size: 1}, {Start: 6, Size: 1},
			},
		},
		{
			Name: "2g.20gb", MemoryMB: 20480, Core: 28, SliceCount: 2,
			Placements: []device.MigPlacement{
				{Start: 0, Size: 2}, {Start: 2, Size: 2}, {Start: 4, Size: 2},
			},
		},
		{
			Name: "3g.40gb", MemoryMB: 40960, Core: 42, SliceCount: 4,
			Placements: []device.MigPlacement{
				{Start: 0, Size: 4}, {Start: 4, Size: 4},
			},
		},
	}
}

func TestCountFittingPodsNvidiaMIG(t *testing.T) {
	resetSuperpodTestDevices(t)
	resetQuotaManager(t)

	newMigGPU := func(allocs ...device.MigAllocation) *device.DeviceUsage {
		used := int64(len(allocs))
		return &device.DeviceUsage{
			ID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice,
			Count: 7, Used: used, Totalmem: 81920, Usedmem: used * 10240,
			Totalcore: 100, Usedcores: used * 14, Health: true, Mode: nvidia.MigMode,
			MigProfiles: testA100MigProfiles(), MigAllocationsInUse: allocs,
		}
	}

	count := func(t *testing.T, gpu *device.DeviceUsage, gpus int64, mem string) int64 {
		t.Helper()
		pod := makeGPUPod("worker", "default", "task", gpus)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse(mem)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = resource.MustParse("0")
		requests, err := device.Resourcereqs(pod)
		assert.NilError(t, err)
		return (&Scheduler{}).countFittingPods(makeNodeUsageMultiDevices("n1", nil, []*device.DeviceUsage{gpu}), pod, requests, math.MaxInt64)
	}

	t.Run("rounds memory up to the covering MIG profile", func(t *testing.T) {
		// 25000 MB needs a 3g.40gb slice, which has only two placements on an 80 GB card.
		assert.Equal(t, int64(2), count(t, newMigGPU(), 1, "25000"))
	})

	t.Run("respects fragmented MIG placements", func(t *testing.T) {
		// Slices at 0 and 4 block both 3g.40gb placements ({0,4} and {4,4}) despite 61440 MB free.
		gpu := newMigGPU(
			device.MigAllocation{Profile: "1g.10gb", Placement: device.MigPlacement{Start: 0, Size: 1}},
			device.MigAllocation{Profile: "1g.10gb", Placement: device.MigPlacement{Start: 4, Size: 1}},
		)
		assert.Equal(t, int64(0), count(t, gpu, 1, "25000"))
	})

	t.Run("counts multi-slice pods on a single MIG GPU", func(t *testing.T) {
		// Seven 1g.10gb slices fit three 2-slice pods on one physical GPU.
		assert.Equal(t, int64(3), count(t, newMigGPU(), 2, "10240"))
	})
}

func TestCountFittingPodsNvidiaMPSV3(t *testing.T) {
	resetSuperpodTestDevices(t)
	resetQuotaManager(t)

	newMPSV3GPU := func(strategy string, geometry nvidia.MPSV3Geometry) *device.DeviceUsage {
		return &device.DeviceUsage{
			ID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice,
			Count: 10, Totalmem: 8192, Totalcore: 100, Health: true, Mode: nvidia.CgroupMode,
			CustomInfo: map[string]any{
				nvidia.CgroupComputeModeKey: nvidia.CgroupComputeMPSV3,
				nvidia.MPSV3ComputeModeKey:  strategy,
				nvidia.MPSV3GeometryKey:     geometry,
			},
		}
	}

	makeMPSV3Pod := func(annotations map[string]string, mem, cores string, containers int) *corev1.Pod {
		pod := makeGPUPod("worker", "default", "task", 1)
		pod.Annotations = annotations
		limits := pod.Spec.Containers[0].Resources.Limits
		limits["hami.io/gpumem"] = resource.MustParse(mem)
		limits["hami.io/gpucores"] = resource.MustParse(cores)
		for len(pod.Spec.Containers) < containers {
			ctr := pod.Spec.Containers[0].DeepCopy()
			ctr.Name = fmt.Sprintf("worker-%d", len(pod.Spec.Containers))
			pod.Spec.Containers = append(pod.Spec.Containers, *ctr)
		}
		return pod
	}

	count := func(t *testing.T, gpu *device.DeviceUsage, pod *corev1.Pod) int64 {
		t.Helper()
		requests, err := device.Resourcereqs(pod)
		assert.NilError(t, err)
		return (&Scheduler{}).countFittingPods(makeNodeUsageMultiDevices("n1", nil, []*device.DeviceUsage{gpu}), pod, requests, math.MaxInt64)
	}

	t.Run("static SM count without numa-bind or gpucores", func(t *testing.T) {
		gpu := newMPSV3GPU(nvidia.MPSV3NamespaceCap, nvidia.MPSV3Geometry{SMs: 72, Chunk: 2})
		pod := makeMPSV3Pod(map[string]string{nvidia.MPSV3SMCountAnnotation: "16"}, "512", "0", 1)
		assert.Equal(t, int64(4), count(t, gpu, pod))
	})

	t.Run("static SM count for a pod without UID", func(t *testing.T) {
		gpu := newMPSV3GPU(nvidia.MPSV3NamespaceCap, nvidia.MPSV3Geometry{SMs: 72, Chunk: 2})
		pod := makeMPSV3Pod(map[string]string{nvidia.MPSV3SMCountAnnotation: "16"}, "512", "0", 1)
		pod.UID = ""
		assert.Equal(t, int64(4), count(t, gpu, pod))
	})

	t.Run("multi-container static SM pod counts each container once", func(t *testing.T) {
		// Two 16-SM containers take 32 SMs per pod, so 2 pods fit on a 72-SM GPU.
		gpu := newMPSV3GPU(nvidia.MPSV3NamespaceCap, nvidia.MPSV3Geometry{SMs: 72, Chunk: 2})
		pod := makeMPSV3Pod(map[string]string{nvidia.MPSV3SMCountAnnotation: "16"}, "512", "0", 2)
		assert.Equal(t, int64(2), count(t, gpu, pod))
	})

	t.Run("remainder SM chunk can only be claimed once", func(t *testing.T) {
		// 188 SMs in 8-SM chunks leaves a 4-SM remainder; 12 SMs claims it once.
		gpu := newMPSV3GPU(nvidia.MPSV3NamespaceCap, nvidia.MPSV3Geometry{SMs: 188, Chunk: 8})
		pod := makeMPSV3Pod(map[string]string{nvidia.MPSV3SMCountAnnotation: "12"}, "512", "0", 1)
		assert.Equal(t, int64(1), count(t, gpu, pod))
	})

	t.Run("incompatible MPS v3 compute mode returns zero", func(t *testing.T) {
		gpu := newMPSV3GPU(nvidia.MPSV3ServerTimeslice, nvidia.MPSV3Geometry{SMs: 72, Chunk: 2})
		pod := makeMPSV3Pod(nil, "1024", "30", 1)
		assert.Equal(t, int64(0), count(t, gpu, pod))
	})

	t.Run("static SM request does not share a GPU with a percentage pod", func(t *testing.T) {
		gpu := newMPSV3GPU(nvidia.MPSV3NamespaceCap, nvidia.MPSV3Geometry{SMs: 72, Chunk: 2})
		gpu.Used, gpu.Usedmem, gpu.Usedcores = 1, 1024, 20
		gpu.PodInfos = []*device.PodInfo{{Pod: makeGPUPod("running", "default", "", 1)}}
		pod := makeMPSV3Pod(map[string]string{nvidia.MPSV3SMCountAnnotation: "16"}, "512", "0", 1)
		assert.Equal(t, int64(0), count(t, gpu, pod))
	})

	t.Run("MPS v3 pod does not count non-MPS-v3 GPUs", func(t *testing.T) {
		gpu := &device.DeviceUsage{
			ID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice,
			Count: 10, Totalmem: 8192, Totalcore: 100, Health: true, Mode: nvidia.HamiCoreMode,
		}
		pod := makeMPSV3Pod(map[string]string{nvidia.MPSV3SMCountAnnotation: "16"}, "512", "0", 1)
		assert.Equal(t, int64(0), count(t, gpu, pod))
	})
}

// A MIG superpod with 1 GPU fits only 2 pods of 25000 MB (rounded to 3g.40gb),
// even though 81920/25000 is 3. Filter must skip small and place all 3 on large.
func TestFilterSuperpodMigCapacity(t *testing.T) {
	resetSuperpodTestDevices(t)
	resetQuotaManager(t)

	pods := make([]*corev1.Pod, 3)
	for i := range pods {
		pods[i] = makeGPUPod(fmt.Sprintf("worker-%d", i), "superpod-mig", "task", 1)
		pods[i].Labels[util.TaskIDLabel] = "task"
		pods[i].Labels[util.SuperpodTotalRequestLabel] = "3"
		pods[i].Annotations = map[string]string{
			util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String(),
		}
		limits := pods[i].Spec.Containers[0].Resources.Limits
		limits["hami.io/gpumem"] = resource.MustParse("25000")
		limits["hami.io/gpucores"] = resource.MustParse("0")
	}

	s := schedulerWithPods(t, pods...)
	t.Cleanup(s.Stop)
	previousClient := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previousClient })
	s.superpodInformersSynced = true

	var nodes []*corev1.Node
	for name, cards := range map[string]int{"small": 1, "large": 2} {
		node := makeNodeWithLabels(name, map[string]string{util.SuperPodIDLabel: name + "-sp"})
		infos := make([]device.DeviceInfo, cards)
		for i := range infos {
			infos[i] = device.DeviceInfo{
				ID: fmt.Sprintf("GPU-%s-%d", name, i), Index: uint(i), Count: 7, Devmem: 81920, Devcore: 100,
				Type: nvidia.NvidiaGPUDevice, Mode: nvidia.MigMode, Health: true, DeviceVendor: nvidia.NvidiaGPUDevice,
				MIGProfiles: testA100MigProfiles(),
			}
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
}
