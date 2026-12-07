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

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

func TestDelayedInformerAddDoesNotOverwriteFilterReservation(t *testing.T) {
	pod := movePod()
	s, kubeClient := filterLeader(t, pod, 1)
	old := filterTo(t, s, kubeClient, pod, moveNodeX)
	s.onUpdatePod(pod, old)
	current := filterTo(t, s, kubeClient, old, moveNodeY)
	s.onAddPod(old)
	assert.Equal(t, trackedNode(s, pod), moveNodeY)
	assert.DeepEqual(t, gpuUsedmem(t, s), map[string]int64{"node-x-gpu-0": 0, "node-y-gpu-0": 1000})
	assert.Equal(t, quotaUsed(s), int64(1000))
	s.onUpdatePod(old, current)
	assert.Equal(t, trackedNode(s, pod), moveNodeY)
}

func TestInformerAddReconcilesCachedAllocation(t *testing.T) {
	pod := movePod()
	s := moveReplica(t)
	old := assignedTo(pod, moveNodeX, 1000)
	s.onAddPod(old)
	moved := assignedTo(pod, moveNodeY, 2000)
	s.onAddPod(moved)
	assert.Equal(t, trackedNode(s, pod), moveNodeY)
	assert.DeepEqual(t, gpuUsedmem(t, s), map[string]int64{"node-x-gpu-0": 0, "node-y-gpu-0": 2000})
	assert.Equal(t, quotaUsed(s), int64(2000))
	// A duplicate add must not charge quota again.
	s.onAddPod(moved)
	assert.Equal(t, quotaUsed(s), int64(2000))
	// The allocation can also change on the same node.
	changed := assignedTo(pod, moveNodeY, 1500)
	s.onAddPod(changed)
	assert.DeepEqual(t, gpuUsedmem(t, s), map[string]int64{"node-x-gpu-0": 0, "node-y-gpu-0": 1500})
	assert.Equal(t, quotaUsed(s), int64(1500))
}

func TestInformerAddAcknowledgesOrEventuallyFollowsFilterWrite(t *testing.T) {
	t.Run("acknowledge", func(t *testing.T) {
		pod := movePod()
		s, kubeClient := filterLeader(t, pod, 1)
		current := filterTo(t, s, kubeClient, pod, moveNodeX)
		s.onAddPod(current)
		assert.Equal(t, len(s.filterWrites), 0)
		assert.Equal(t, trackedNode(s, pod), moveNodeX)
		assert.Equal(t, quotaUsed(s), int64(1000))
	})
	t.Run("settled", func(t *testing.T) {
		pod := movePod()
		s, kubeClient := filterLeader(t, pod, 1)
		current := filterTo(t, s, kubeClient, pod, moveNodeX)
		other := assignedTo(current, moveNodeY, 2000)
		write := s.filterWrites[pod.UID]
		write.at = write.at.Add(-filterWriteSettle)
		s.filterWrites[pod.UID] = write
		s.onAddPod(other)
		assert.Equal(t, trackedNode(s, pod), moveNodeY)
		assert.Equal(t, quotaUsed(s), int64(2000))
		assert.Equal(t, len(s.filterWrites), 0)
	})
}

func TestInformerAddUpdatesRawAndEffectiveGPUSet(t *testing.T) {
	pod := movePod()
	s := moveReplica(t)
	old := assignedTo(pod, moveNodeX, 1000)
	s.onAddPod(old)
	changed := old.DeepCopy()
	devices := device.EncodePodSingleDevice(device.PodSingleDevice{{{UUID: "node-x-gpu-1", Type: nvidia.NvidiaGPUDevice, Usedmem: 1500}}})
	changed.Annotations[device.SupportDevices[nvidia.NvidiaGPUDevice]] = devices
	changed.Annotations[device.InRequestDevices[nvidia.NvidiaGPUDevice]] = devices
	s.onAddPod(changed)
	pi, found := s.podManager.GetPod(pod)
	assert.Assert(t, found)
	assert.Equal(t, pi.Devices[nvidia.NvidiaGPUDevice][0][0].UUID, "node-x-gpu-1")
	assert.Equal(t, pi.RawDevices[nvidia.NvidiaGPUDevice][0][0].UUID, "node-x-gpu-1")
	assert.Equal(t, quotaUsed(s), int64(1500))
}
