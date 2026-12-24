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
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// gpuPodOf1000MiB returns a superpod task pod asking for 1000 MiB and 1% of
// the cores of one GPU, so memory alone decides how many copies fit.
func gpuPodOf1000MiB() *corev1.Pod {
	pod := makeGPUPod("pod", "default", "task-1", 1)
	pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(1, resource.BinarySI)
	return pod
}

// reservingOn returns a reservation of mem MiB on gpu of node for another pod.
func reservingOn(name, node, gpu string, mem int64) *gpuReservation {
	return &gpuReservation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: k8stypes.UID(name), CreationTimestamp: metav1.Now()},
		Spec: gpuReservationSpec{
			NodeName: node, Devices: []reservedDevice{{UUID: gpu, MemoryMiB: mem}},
			PodUID: "someone-else", TTLSeconds: 60,
		},
	}
}

func TestSuperpodCapacityLeavesReservedDevices(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	pod := gpuPodOf1000MiB()

	// 8 copies of 1000 MiB fit on the 8000 MiB GPU.
	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, pod)
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(8))

	withReservations(t, s, reservingOn("r", "n-sp1", "n-sp1-gpu0", 6000))
	capacities, err = s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, pod)
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(2), "Filter keeps 6000 MiB for the reservation")

	own := reservingOn("own", "n-sp1", "n-sp1-gpu0", 6000)
	own.Spec.PodUID = pod.UID
	withReservations(t, s, own)
	capacities, err = s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, pod)
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(8), "the pod's own reservation is not held back from it")
}

func TestSuperpodFilterSkipsASuperpodWhoseRoomIsReserved(t *testing.T) {
	s := newSuperpodTestScheduler()
	sp1 := map[string]string{util.SuperPodIDLabel: "sp-1"}
	sp2 := map[string]string{util.SuperPodIDLabel: "sp-2"}
	// sp-1 is the closest fit for 4 pods unless its reserved memory counts.
	s.registerSuperpodNode("n-sp1", sp1, 1, 10)
	s.registerSuperpodNode("n-sp2", sp2, 2, 10)
	withReservations(t, s, reservingOn("r", "n-sp1", "n-sp1-gpu0", 6000))

	pod := gpuPodOf1000MiB()
	pod.Labels[util.TaskIDLabel] = "task-1"
	pod.Labels[util.SuperpodTotalRequestLabel] = "4"
	ctx := &superpodContext{
		TaskID:          "task-1",
		Superpods:       map[string]struct{}{},
		PreferredRacks:  map[string]struct{}{},
		RackFittingPods: make(map[string]map[string]int64),
	}
	nodes := map[string]*NodeUsage{
		"n-sp1": makeNodeUsageWithPhysicalCount("n-sp1", sp1, 1, 10, 0),
		"n-sp2": makeNodeUsageWithPhysicalCount("n-sp2", sp2, 2, 10, 0),
	}
	failed := map[string]string{}

	assert.NilError(t, s.applySuperpodFilter(ctx, pod, &nodes, failed))
	assert.Equal(t, failed["n-sp1"], common.SuperpodInsufficientCapacity, "2 of the 4 pods fit next to the reservation")
	assert.Assert(t, nodes["n-sp2"] != nil)
	assert.Equal(t, len(nodes), 1)
}

// Task b wants 2 pods and has 1 running in sp-1, the other one is pending.
func TestSuperpodCapacityCountsAReservedReplicaOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gpus  int64
		node  string
		owner k8stypes.UID
		want  int64
	}{
		{"no reservation", 1, "", "", 6},
		{"for the pending pod", 1, "n-sp1", "b1-uid", 6},
		{"for a pod outside the task", 1, "n-sp1", "someone-else", 5},
		{"for the pending pod in another superpod", 1, "n-sp2", "b1-uid", 6},
		{"of 1 of the 2 GPUs the pending pod needs", 2, "n-sp1", "b1-uid", 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, int(tc.gpus), 10)
			s.registerSuperpodNode("n-sp2", map[string]string{util.SuperPodIDLabel: "sp-2"}, 1, 10)

			running, pending := makeGPUPod("b0", "default", "b", tc.gpus), makeGPUPod("b1", "default", "b", tc.gpus)
			for _, pod := range []*corev1.Pod{running, pending} {
				pod.Labels[util.TaskIDLabel] = "b"
				pod.Labels[util.SuperpodTotalRequestLabel] = fmt.Sprint(2 * tc.gpus)
				delete(pod.Spec.Containers[0].Resources.Limits, "hami.io/gpucores")
			}
			running.Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}
			s.podLister = newTestPodLister(t, running, pending)
			var used device.ContainerDevices
			for i := range tc.gpus {
				used = append(used, device.ContainerDevice{UUID: fmt.Sprintf("n-sp1-gpu%d", i), Type: nvidia.NvidiaGPUDevice, Usedmem: 1000})
			}
			s.podManager.AddPod(running, "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {used}})
			if tc.node != "" {
				r := reservingOn("r", tc.node, tc.node+"-gpu0", 1000)
				r.Spec.PodUID = tc.owner
				withReservations(t, s, r)
			}

			capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, gpuPodOf1000MiB())
			assert.NilError(t, err)
			assert.Equal(t, capacities["sp-1"], tc.want)
		})
	}
}

// reservedReplicas returns pending pods of task, each asking for 1000 MiB.
func reservedReplicas(task string, total int) []*corev1.Pod {
	var pods []*corev1.Pod
	for i := range total {
		pod := makeGPUPod(fmt.Sprintf("%s%d", task, i), "default", task, 1)
		pod.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour))
		pod.Labels[util.TaskIDLabel] = task
		pod.Labels[util.SuperpodTotalRequestLabel] = fmt.Sprint(total)
		delete(pod.Spec.Containers[0].Resources.Limits, "hami.io/gpucores")
		pods = append(pods, pod)
	}
	return pods
}

func TestSuperpodCapacityHasRoomForAFullyReservedTask(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	pods := reservedReplicas("a", 8)
	other := reservedReplicas("other", 1)[0]
	s.podLister = newTestPodLister(t, append(pods, other)...)
	var reservations []*gpuReservation
	for _, pod := range pods {
		r := reservingOn("r-"+pod.Name, "n-sp1", "n-sp1-gpu0", 1000)
		r.Spec.PodUID = pod.UID
		reservations = append(reservations, r)
	}
	withReservations(t, s, reservations...)

	for _, pod := range pods {
		capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, pod)
		assert.NilError(t, err)
		assert.Equal(t, capacities["sp-1"], int64(8), pod.Name)
	}
	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, other)
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(0), "another task does not get the reserved room")
}

func TestSuperpodCapacityKeepsAnUncoveredReplicaOutstanding(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	b := reservedReplicas("b", 2)
	small := makeGPUPod("small", "default", "", 1)
	s.podLister = newTestPodLister(t, b...)
	use := func(pod *corev1.Pod, mem int64) {
		s.podManager.AddPod(pod, "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: mem}}}})
	}
	b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}
	use(b[0], 1000)
	use(small, 500)
	r := reservingOn("r", "n-sp1", "n-sp1-gpu0", 500)
	r.Spec.PodUID = b[1].UID
	withReservations(t, s, r)

	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, gpuPodOf1000MiB())
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(5), "500 MiB do not cover the 1000 MiB of the pending pod")
}

func TestSuperpodCapacityMatchesANamedPodBeforeASelector(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	b := reservedReplicas("b", 3)
	b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "3"}
	s.podLister = newTestPodLister(t, b...)
	s.podManager.AddPod(b[0], "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000}}}})
	b[1].Labels["reserved"], b[2].Labels["reserved"] = "yes", "yes"
	selector := reservingOn("a-selector", "n-sp1", "n-sp1-gpu0", 1000)
	selector.Spec.PodUID = ""
	selector.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"reserved": "yes"}}
	named := reservingOn("b-named", "n-sp1", "n-sp1-gpu0", 1000)
	named.Spec.PodUID = b[1].UID
	named.CreationTimestamp = metav1.NewTime(selector.CreationTimestamp.Add(time.Second))
	withReservations(t, s, selector, named)

	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, gpuPodOf1000MiB())
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(5), "both pending pods have their reservation")
}
