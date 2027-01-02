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
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

// TestCountFittingPodsFollowsNvidiaCoreRules checks that the superpod
// estimate refuses the GPUs NVIDIA Fit refuses: a whole-core request on a GPU
// that already has a pod, and a request without cores on a GPU whose cores
// are all taken. It must keep the GPUs Fit takes in MIG and MPS v3 mode.
func TestCountFittingPodsFollowsNvidiaCoreRules(t *testing.T) {
	resetSuperpodTestDevices(t)

	var annotations map[string]string
	fitCount := func(t *testing.T, node *NodeUsage, cores int64) (int64, bool) {
		t.Helper()
		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Annotations = annotations
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(cores, resource.BinarySI)
		requests, err := device.Resourcereqs(pod)
		assert.NilError(t, err)
		gpu := node.Devices.DeviceLists[0].Device
		fit, _, _ := device.GetDevices()[nvidia.NvidiaGPUDevice].Fit([]*device.DeviceUsage{gpu}, requests[0][nvidia.NvidiaGPUDevice], pod, node.NodeInfo, &device.PodDevices{})
		return (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64), fit
	}

	t.Run("whole-core request on a shared GPU", func(t *testing.T) {
		// One pod without a core request already runs on the GPU.
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 1)
		node.Devices.DeviceLists[0].Device.Usedmem = 1000
		got, fit := fitCount(t, node, 100)
		assert.Assert(t, !fit, "NVIDIA Fit should refuse the shared GPU")
		assert.Equal(t, int64(0), got)
	})

	t.Run("request without cores on a GPU with all cores taken", func(t *testing.T) {
		// A pod holding all 100 cores and 1000 MB already runs on the GPU.
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 1)
		node.Devices.DeviceLists[0].Device.Usedmem = 1000
		node.Devices.DeviceLists[0].Device.Usedcores = 100
		got, fit := fitCount(t, node, 0)
		assert.Assert(t, !fit, "NVIDIA Fit should refuse the GPU with no cores left")
		assert.Equal(t, int64(0), got)
	})

	t.Run("gpucores on a shared MIG GPU", func(t *testing.T) {
		// The profile fixes the cores, so Fit ignores gpucores there.
		for _, cores := range []int64{60, 100} {
			node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 3)
			gpu := node.Devices.DeviceLists[0].Device
			gpu.Mode, gpu.Usedmem, gpu.Usedcores = nvidia.MigMode, 3000, 45
			gpu.MigProfiles = []device.MigProfile{{Name: "1g.1gb", MemoryMB: 1000, Core: 15, SliceCount: 1, InstanceCount: 7,
				Placements: []device.MigPlacement{{Start: 6, Size: 1}}}}
			got, fit := fitCount(t, node, cores)
			assert.Assert(t, fit, "NVIDIA Fit should take the free slice")
			assert.Assert(t, got > 0)
		}
	})

	mpsV3Node := func(usedcores int64) *NodeUsage {
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 0)
		gpu := node.Devices.DeviceLists[0].Device
		gpu.Mode, gpu.Usedcores = nvidia.CgroupMode, usedcores
		gpu.CustomInfo = map[string]any{
			nvidia.CgroupComputeModeKey: nvidia.CgroupComputeMPSV3,
			nvidia.MPSV3ComputeModeKey:  nvidia.MPSV3NamespaceCap,
			nvidia.MPSV3GeometryKey:     nvidia.MPSV3Geometry{SMs: 188, Chunk: 8},
		}
		return node
	}

	t.Run("MPS v3 request without cores takes the whole GPU", func(t *testing.T) {
		got, fit := fitCount(t, mpsV3Node(0), 0)
		assert.Assert(t, fit)
		assert.Equal(t, int64(1), got)
	})

	t.Run("MPS v3 static SMs fit past the rounded core charges", func(t *testing.T) {
		annotations = map[string]string{nvidia.MPSV3SMCountAnnotation: "8"}
		got, fit := fitCount(t, mpsV3Node(100), 0)
		assert.Assert(t, fit)
		assert.Assert(t, got > 0)
	})

	t.Run("MPS v3 static SMs of counted pods are taken with numa-bind", func(t *testing.T) {
		annotations = map[string]string{nvidia.MPSV3SMCountAnnotation: "16", nvidia.NumaBind: "true"}
		node := mpsV3Node(0)
		node.Devices.DeviceLists[0].Device.CustomInfo[nvidia.MPSV3GeometryKey] = nvidia.MPSV3Geometry{SMs: 72, Chunk: 2}
		got, fit := fitCount(t, node, 23)
		assert.Assert(t, fit)
		assert.Equal(t, int64(4), got)
	})
}
