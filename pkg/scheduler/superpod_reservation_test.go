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
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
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
	assert.Assert(t, strings.Contains(failed["n-sp1"], common.SuperpodInsufficientCapacity), "2 of the 4 pods fit next to the reservation")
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

// The GPU has 8000 MiB. b0 of task b runs on it, and b1 is pending with a
// reservation that is smaller than its request.
func TestSuperpodCapacityChargesWhatAReservationLacks(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		usedMem, needMem      int64
		needCores, reserveMem int64
		incomingCores, want   int64
	}{
		{"cores, next to pods that need few", 1000, 1000, 30, 1000, 1, 6},
		{"cores, next to pods that need them", 1000, 1000, 30, 1000, 30, 1},
		{"memory that is free", 1500, 1000, 0, 500, 1, 5},
		{"much memory that is free", 1000, 4000, 0, 1000, 1, 3},
		{"memory that is not free, the reservation counts once", 5000, 4000, 0, 1000, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
			b := reservedReplicas("b", 2)
			limits := b[1].Spec.Containers[0].Resources.Limits
			limits["hami.io/gpumem"] = *resource.NewQuantity(tc.needMem, resource.BinarySI)
			if tc.needCores > 0 {
				limits["hami.io/gpucores"] = *resource.NewQuantity(tc.needCores, resource.BinarySI)
			}
			b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}
			s.podLister = newTestPodLister(t, b...)
			s.podManager.AddPod(b[0], "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: tc.usedMem, Usedcores: tc.needCores}}}})
			r := reservingOn("r", "n-sp1", "n-sp1-gpu0", tc.reserveMem)
			r.Spec.PodUID = b[1].UID
			withReservations(t, s, r)

			incoming := gpuPodOf1000MiB()
			incoming.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(tc.incomingCores, resource.BinarySI)
			capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, incoming)
			assert.NilError(t, err)
			assert.Equal(t, capacities["sp-1"], tc.want)
		})
	}
}

// The older reservation selects b1 and b2, the newer one is for b1 only.
func TestSuperpodCapacityMatchesEveryReservation(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	b := reservedReplicas("b", 3)
	b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "3"}
	b[1].Labels["reserved"], b[2].Labels["reserved"] = "yes", "yes"
	b[1].Labels["first"] = "yes"
	s.podLister = newTestPodLister(t, b...)
	s.podManager.AddPod(b[0], "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000}}}})

	broad := reservingOn("a-broad", "n-sp1", "n-sp1-gpu0", 1000)
	broad.Spec.PodUID, broad.Spec.PodSelector = "", &metav1.LabelSelector{MatchLabels: map[string]string{"reserved": "yes"}}
	byLabel := reservingOn("b-narrow", "n-sp1", "n-sp1-gpu0", 1000)
	byLabel.Spec.PodUID, byLabel.Spec.PodSelector = "", &metav1.LabelSelector{MatchLabels: map[string]string{"first": "yes"}}
	byUID := reservingOn("b-narrow", "n-sp1", "n-sp1-gpu0", 1000)
	byUID.Spec.PodUID = b[1].UID
	for name, narrow := range map[string]*gpuReservation{"by label": byLabel, "by UID": byUID} {
		t.Run(name, func(t *testing.T) {
			narrow.CreationTimestamp = metav1.NewTime(broad.CreationTimestamp.Add(time.Second))
			withReservations(t, s, broad, narrow)
			capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, gpuPodOf1000MiB())
			assert.NilError(t, err)
			assert.Equal(t, capacities["sp-1"], int64(5), "both pending pods have their reservation")
		})
	}
}

// b1 waits for 4000 MiB on one GPU, and 1000 MiB of both GPUs are reserved for
// it. It only fits on gpu0, 6000 MiB of gpu1 are in use.
func TestSuperpodCapacityChargesTheGPUThatThePodGets(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 2, 10)
	b := reservedReplicas("b", 2)
	b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}
	b[1].Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse("4000")
	s.podLister = newTestPodLister(t, b...)
	s.podManager.AddPod(b[0], "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu1", Type: nvidia.NvidiaGPUDevice, Usedmem: 6000}}}})
	r := reservingOn("r", "n-sp1", "n-sp1-gpu0", 1000)
	r.Spec.Devices = append(r.Spec.Devices, reservedDevice{UUID: "n-sp1-gpu1", MemoryMiB: 1000})
	r.Spec.PodUID = b[1].UID
	withReservations(t, s, r)

	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, gpuPodOf1000MiB())
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(6), "4 on gpu0 and 2 on gpu1")
}

// A reservation holds GPU shares only. The node has 2 CPUs, b0 uses one and b1
// needs the other.
func TestSuperpodCapacityKeepsTheCPUOfAReservedReplica(t *testing.T) {
	s := newSuperpodTestScheduler()
	node := makeNodeWithLabels("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"})
	node.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
	s.addNode("n-sp1", &device.NodeInfo{ID: "n-sp1", Node: node, Devices: map[string][]device.DeviceInfo{
		nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("n-sp1-gpu0", 0, 10)},
	}})
	b, incoming := reservedReplicas("b", 2), gpuPodOf1000MiB()
	for _, pod := range append(b, incoming) {
		pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
	}
	b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}
	s.podLister = newTestPodLister(t, b...)
	s.podManager.AddPod(b[0], "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000}}}})
	r := reservingOn("r", "n-sp1", "n-sp1-gpu0", 1000)
	r.Spec.PodUID = b[1].UID
	withReservations(t, s, r)

	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, incoming)
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(0))
}

// A GPUReservation names a pod, not a task pod. Its owner still needs host
// resources even without a hami.io/taskid label, so the superpod capacity must
// keep the room for it.
func TestSuperpodCapacityCountsAReservationOwnerWithoutTaskID(t *testing.T) {
	s := newSuperpodTestScheduler()
	node := makeNodeWithLabels("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"})
	node.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
	s.addNode("n-sp1", &device.NodeInfo{ID: "n-sp1", Node: node, Devices: map[string][]device.DeviceInfo{
		nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("n-sp1-gpu0", 0, 10)},
	}})
	running := makeGPUPod("running", "default", "", 1)
	delete(running.Spec.Containers[0].Resources.Limits, "hami.io/gpu")
	delete(running.Spec.Containers[0].Resources.Limits, "hami.io/gpumem")
	delete(running.Spec.Containers[0].Resources.Limits, "hami.io/gpucores")
	running.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
	owner := makeGPUPod("owner", "default", "", 1)
	owner.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
	incoming := gpuPodOf1000MiB()
	incoming.Labels[util.TaskIDLabel] = "task-1"
	incoming.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
	s.podLister = newTestPodLister(t, owner)
	s.podManager.AddPod(running, "n-sp1", device.PodDevices{})
	r := reservingOn("r", "n-sp1", "n-sp1-gpu0", 1000)
	r.Spec.PodUID = owner.UID
	withReservations(t, s, r)

	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, incoming)
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(0), "running uses 1 CPU, the owner needs 1, and the incoming pod needs 1")
}

// Only NVIDIA GPUs are reserved. Another pod with the selected labels must not
// take the reservation from the pod that waits for the GPU.
func TestSuperpodCapacitySkipsReservationOwnersWithoutNvidiaGPU(t *testing.T) {
	resetSuperpodTestDevices(t)
	device.DevicesMap[amd.AMDDevice] = amd.InitAMDGPUDevice(amd.AMDConfig{ResourceCountName: "amd.com/gpu"})
	oneAMD := corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}
	for _, tc := range []struct {
		name, taskID string
		limits       corev1.ResourceList
	}{
		{"no device", "", nil},
		{"no device, with taskid", "web", nil},
		{"AMD GPU", "", oneAMD},
		{"AMD GPU, with taskid", "web", oneAMD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			node := makeNodeWithLabels("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"})
			node.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}
			amdGPU := makeGPUDeviceInfo("n-sp1-amd0", 0, 10)
			amdGPU.Type, amdGPU.DeviceVendor = amd.AMDDevice, amd.AMDDevice
			s.addNode("n-sp1", &device.NodeInfo{ID: "n-sp1", Node: node, Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("n-sp1-gpu0", 0, 10)}, amd.AMDDevice: {amdGPU},
			}})
			other, owner, incoming := makeGPUPod("a-other", "default", "", 1), makeGPUPod("owner", "default", "", 1), gpuPodOf1000MiB()
			incoming.Labels[util.TaskIDLabel] = "task-1"
			if tc.taskID != "" {
				other.Labels[util.TaskIDLabel] = tc.taskID
			}
			other.Spec.Containers[0].Resources.Limits = tc.limits
			for _, pod := range []*corev1.Pod{other, owner} {
				pod.Labels["app"] = "x"
				pod.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour))
			}
			for pod, cpu := range map[*corev1.Pod]string{other: "100m", owner: "3", incoming: "1"} {
				pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}
			}
			s.podLister = newTestPodLister(t, other, owner)
			r := reservingOn("r", "n-sp1", "n-sp1-gpu0", 1000)
			r.Spec.PodUID, r.Spec.PodSelector = "", &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}
			withReservations(t, s, r)

			capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, incoming)
			assert.NilError(t, err)
			assert.Equal(t, capacities["sp-1"], int64(1), "the owner needs 3 of the 4 CPUs")
		})
	}
}

func TestSuperpodCapacityIgnoresAReservationItsPodCannotUse(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	s.registerSuperpodNode("n2-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	a := reservedReplicas("a", 2)
	s.podLister = newTestPodLister(t, a...)
	r := reservingOn("r", "n-sp1", "n-sp1-gpu0", 1000)
	r.Spec.PodUID = a[1].UID
	withReservations(t, s, r)
	for _, tc := range []struct {
		excluded string
		want     int64
	}{{"another-gpu", 16}, {"n-sp1-gpu0", 15}} {
		a[1].Annotations = map[string]string{nvidia.GPUNoUseUUID: tc.excluded}
		capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, a[0])
		assert.NilError(t, err)
		assert.Equal(t, capacities["sp-1"], tc.want, "a1 does not use %s", tc.excluded)
	}
}

// 1800 MiB of the GPU are free, so with 500 MiB reserved for each, only one of
// b1 and b2 gets its 1000 MiB there.
func TestSuperpodCapacityCountsAnOwnerWithoutRoomOnce(t *testing.T) {
	s := newSuperpodTestScheduler()
	sp1 := map[string]string{util.SuperPodIDLabel: "sp-1"}
	s.registerSuperpodNode("n1", sp1, 1, 10)
	s.registerSuperpodNode("n2", sp1, 1, 100)
	b := reservedReplicas("b", 3)
	b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "3"}
	s.podLister = newTestPodLister(t, b...)
	s.podManager.AddPod(b[0], "n1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 6200}}}})
	r1, r2 := reservingOn("r1", "n1", "n1-gpu0", 500), reservingOn("r2", "n1", "n1-gpu0", 500)
	r1.Spec.PodUID, r2.Spec.PodUID = b[1].UID, b[2].UID
	withReservations(t, s, r1, r2)

	incoming := gpuPodOf1000MiB()
	incoming.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse("500")
	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, incoming)
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(16), "n2 has room for 16, and 300 MiB are left on n1")
}

// The reservation takes over the 3000 MiB of a victim that still runs.
func TestSuperpodCapacityCountsATakenOverShareOnce(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	a, victim := reservedReplicas("a", 2), makeGPUPod("victim", "default", "", 1)
	a[1].Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse("3000")
	s.podLister = newTestPodLister(t, a...)
	s.podManager.AddPod(victim, "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 3000}}}})
	r := reservingOn("r", "n-sp1", "n-sp1-gpu0", 3000)
	r.Spec.PodUID, r.Spec.TakesOver = a[1].UID, []k8stypes.UID{victim.UID}
	withReservations(t, s, r)

	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, a[0])
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(6), "5 next to the victim, and the pod that replaces it")
}

// Both reservations end when b1 gets its 1000 MiB.
func TestSuperpodCapacityEndsAllReservationsOfAnOwner(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	b := reservedReplicas("b", 2)
	b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}
	s.podLister = newTestPodLister(t, b...)
	s.podManager.AddPod(b[0], "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000}}}})
	r1, r2 := reservingOn("r1", "n-sp1", "n-sp1-gpu0", 3000), reservingOn("r2", "n-sp1", "n-sp1-gpu0", 3000)
	r1.Spec.PodUID, r2.Spec.PodUID = b[1].UID, b[1].UID
	withReservations(t, s, r1, r2)

	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, gpuPodOf1000MiB())
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(6))
}

// b1 matches the reservations of both nodes and can only use up one of them.
func TestSuperpodCapacityKeepsASelectorReservationOnAnotherNode(t *testing.T) {
	s := newSuperpodTestScheduler()
	sp1 := map[string]string{util.SuperPodIDLabel: "sp-1"}
	s.registerSuperpodNode("n1", sp1, 1, 10)
	s.registerSuperpodNode("n2", sp1, 1, 10)
	b := reservedReplicas("b", 2)
	b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}
	b[1].Labels["reserved"] = "yes"
	s.podLister = newTestPodLister(t, b...)
	s.podManager.AddPod(b[0], "n1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000}}}})
	r1, r2 := reservingOn("r1", "n1", "n1-gpu0", 3000), reservingOn("r2", "n2", "n2-gpu0", 3000)
	for _, r := range []*gpuReservation{r1, r2} {
		r.Spec.PodUID, r.Spec.PodSelector = "", &metav1.LabelSelector{MatchLabels: map[string]string{"reserved": "yes"}}
	}
	withReservations(t, s, r1, r2)

	for _, state := range []string{"b1 waits", "b1 has its devices"} {
		capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, gpuPodOf1000MiB())
		assert.NilError(t, err)
		assert.Equal(t, capacities["sp-1"], int64(11), state)
		s.podManager.AddPod(b[1], "n1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000}}}})
	}
}

// Two reservations of 3000 MiB name the same victim, which only has 3000 MiB.
func TestReservationsShareAVictimOnce(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	a, victim := reservedReplicas("a", 3), makeGPUPod("victim", "default", "", 1)
	for _, pod := range a {
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse("3000")
	}
	s.podLister = newTestPodLister(t, a...)
	s.podManager.AddPod(victim, "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 3000}}}})
	r1, r2 := reservingOn("r1", "n-sp1", "n-sp1-gpu0", 3000), reservingOn("r2", "n-sp1", "n-sp1-gpu0", 3000)
	r1.Spec.PodUID, r2.Spec.PodUID = a[1].UID, a[2].UID
	r1.Spec.TakesOver, r2.Spec.TakesOver = []k8stypes.UID{victim.UID}, []k8stypes.UID{victim.UID}
	withReservations(t, s, r1, r2)

	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, a[0])
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-1"], int64(2), "three pods need 9000 MiB")

	var held int64
	for _, entry := range s.reservedFrom(a[0], nil) {
		held += entry.Devices[nvidia.NvidiaGPUDevice][0][0].Usedmem
	}
	assert.Equal(t, held, int64(3000), "Filter holds back what the victim does not cover")
}

// a1 has a reservation on a node that it cannot run on.
func TestSuperpodCapacityChecksTheNodeOfAReservedReplica(t *testing.T) {
	for name, exclude := range map[string]func(pod *corev1.Pod, node *corev1.Node){
		"node selector": func(pod *corev1.Pod, _ *corev1.Node) { pod.Spec.NodeSelector = map[string]string{"zone": "other"} },
		"taint": func(pod *corev1.Pod, node *corev1.Node) {
			node.Spec.Taints = []corev1.Taint{{Key: "a0-only", Effect: corev1.TaintEffectNoSchedule}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			node := makeNodeWithLabels("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"})
			a, victim := reservedReplicas("a", 2), makeGPUPod("victim", "default", "", 1)
			for _, pod := range a {
				pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse("3000")
			}
			a[0].Spec.Tolerations = []corev1.Toleration{{Key: "a0-only", Operator: corev1.TolerationOpExists}}
			exclude(a[1], node)
			s.addNode("n-sp1", &device.NodeInfo{ID: "n-sp1", Node: node, Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("n-sp1-gpu0", 0, 10)},
			}})
			// a1 can run here, 2 pods of 3000 MiB fit.
			s.registerSuperpodNode("n2-sp1", map[string]string{util.SuperPodIDLabel: "sp-1", "zone": "other"}, 1, 10)
			s.podLister = newTestPodLister(t, a...)
			s.podManager.AddPod(victim, "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000}}}})
			r := reservingOn("r", "n-sp1", "n-sp1-gpu0", 3000)
			r.Spec.PodUID, r.Spec.TakesOver = a[1].UID, []k8stypes.UID{victim.UID}
			withReservations(t, s, r)

			capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, a[0])
			assert.NilError(t, err)
			assert.Equal(t, capacities["sp-1"], int64(3))
		})
	}
}

// b runs in sp-1, so b1 does not get the 4000 MiB it needs on sp-2.
func TestSuperpodCapacityKeepsAReservationOutsideTheTasksSuperpod(t *testing.T) {
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 10)
	s.registerSuperpodNode("n-sp2", map[string]string{util.SuperPodIDLabel: "sp-2"}, 1, 10)
	s.nodeLister = newTestNodeLister(t,
		makeNodeWithLabels("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}),
		makeNodeWithLabels("n-sp2", map[string]string{util.SuperPodIDLabel: "sp-2"}))
	b := reservedReplicas("b", 2)
	b[0].Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}
	b[1].Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: "superpod"}
	b[1].Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse("4000")
	s.podLister = newTestPodLister(t, b...)
	s.podManager.AddPod(b[0], "n-sp1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000}}}})
	r := reservingOn("r", "n-sp2", "n-sp2-gpu0", 1000)
	r.Spec.PodUID = b[1].UID
	withReservations(t, s, r)

	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-2": {}}, gpuPodOf1000MiB())
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp-2"], int64(7))
}
