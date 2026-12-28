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

// TestCountFittingPodsWithContainersOfDifferentCores checks the superpod
// estimate for a pod whose containers ask for different cores: one takes a
// whole GPU, the other no cores. NVIDIA Fit gives the first an idle GPU and
// cannot put the second on that GPU, so the pod needs two GPUs, one of them
// idle. Averaging the cores over the pod's GPUs hides both rules.
func TestCountFittingPodsWithContainersOfDifferentCores(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		gpus int
		want int64
	}{
		{gpus: 2, want: 1},
		{gpus: 3, want: 2},
		{gpus: 4, want: 2},
	} {
		node := makeNodeUsageWithPhysicalCount("n1", nil, tc.gpus, 10, 0)
		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(100, resource.BinarySI)
		sidecar := pod.Spec.Containers[0].DeepCopy()
		sidecar.Name = "sidecar"
		sidecar.Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(0, resource.BinarySI)
		pod.Spec.Containers = append(pod.Spec.Containers, *sidecar)
		requests, err := device.Resourcereqs(pod)
		assert.NilError(t, err)

		byFit := countPodsByFit(node, pod, requests, nvidia.NvidiaGPUDevice, math.MaxInt64)
		assert.Equal(t, tc.want, byFit, "%d GPUs: placing pods with NVIDIA Fit", tc.gpus)
		got := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)
		assert.Equal(t, tc.want, got, "%d GPUs: superpod estimate", tc.gpus)
	}
}
