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

	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

// mpsV3Node registers node-x with one GPU that the cgroup backend shares through
// mps-v3 with the given compute strategy.
func mpsV3Node(t *testing.T, s *Scheduler, strategy string) {
	t.Helper()
	info := testNodeInfo(moveNodeX, 1)
	info.Devices[nvidia.NvidiaGPUDevice][0].Mode = nvidia.CgroupMode
	info.Devices[nvidia.NvidiaGPUDevice][0].CustomInfo = map[string]any{
		nvidia.CgroupComputeModeKey: nvidia.CgroupComputeMPSV3,
		nvidia.MPSV3ComputeModeKey:  strategy,
	}
	s.addNode(moveNodeX, info)
}

// A reservation only holds memory and cores. On an mps-v3 GPU the pods next to
// it are also matched by compute strategy and SM partition, which a
// reservation has neither of, so it is refused like on an MPS GPU.
func Test_syncReservations_RefusesMPSV3(t *testing.T) {
	s := nominationScheduler(t)
	mpsV3Node(t, s, nvidia.MPSV3NamespaceCap)
	phase, message := withReservations(t, s, reserving("r", "owner", 1000))("r")
	assert.Equal(t, phase, reservationReleased)
	assert.Equal(t, message, "GPU "+reservedGPU+" is in "+nvidia.CgroupComputeMPSV3+" mode")
}

// A refused reservation of 1000 MiB must not keep a server-timeslice pod off the
// other 7192 MiB of the GPU.
func Test_Filter_MPSV3PodNextToReservation(t *testing.T) {
	other := asking("other", 0, 1000)
	other.Annotations = map[string]string{nvidia.MPSV3ComputeModeAnnotation: nvidia.MPSV3ServerTimeslice}
	s := nominationScheduler(t, other)
	mpsV3Node(t, s, nvidia.MPSV3ServerTimeslice)
	assert.Assert(t, filterOn(t, s, other, moveNodeX), "fits without the reservation")
	s.podManager.DelPod(other)

	sync := withReservations(t, s, reserving("r", "owner", 1000))
	sync("r")
	assert.Assert(t, filterOn(t, s, other, moveNodeX), "7192 MiB are free next to the reservation")
}
