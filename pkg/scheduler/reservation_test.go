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
	"context"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
)

const reservedGPU = moveNodeX + "-gpu-0"

// reserving returns a reservation of mem MiB on the 8192 MiB GPU of node-x for
// the pod with the UID owner.
func reserving(name, owner string, mem int64, takesOver ...k8stypes.UID) *gpuReservation {
	return &gpuReservation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: k8stypes.UID(name), CreationTimestamp: metav1.Now()},
		Spec: gpuReservationSpec{
			NodeName: moveNodeX, Devices: []reservedDevice{{UUID: reservedGPU, MemoryMiB: mem}},
			PodUID: k8stypes.UID(owner), TakesOver: takesOver, TTLSeconds: 60,
		},
	}
}

// enableReservations sets --gpu-reservations for the test.
func enableReservations(t *testing.T) {
	t.Helper()
	previous := config.GPUReservations
	config.GPUReservations = true
	t.Cleanup(func() { config.GPUReservations = previous })
}

// withReservations gives s the reservations, and returns a function that runs
// the leader's sync, shows s the result and returns the phase and message.
func withReservations(t *testing.T, s *Scheduler, reservations ...*gpuReservation) func(name string) (string, string) {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	var objs []runtime.Object
	for _, r := range reservations {
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(r)
		assert.NilError(t, err)
		obj := &unstructured.Unstructured{Object: content}
		obj.SetAPIVersion("hami.io/v1alpha1")
		obj.SetKind("GPUReservation")
		assert.NilError(t, indexer.Add(obj))
		objs = append(objs, obj)
	}
	enableReservations(t)
	s.reservationLister = cache.NewGenericLister(indexer, gpuReservations.GroupResource())
	s.dynamicClient = fake.NewSimpleDynamicClient(runtime.NewScheme(), objs...)
	s.synced.Store(true)
	return func(name string) (string, string) {
		t.Helper()
		s.syncReservations()
		list, err := s.dynamicClient.Resource(gpuReservations).List(context.Background(), metav1.ListOptions{})
		assert.NilError(t, err)
		var phase, message string
		for i := range list.Items {
			assert.NilError(t, indexer.Update(&list.Items[i]))
			if list.Items[i].GetName() == name {
				phase, _, _ = unstructured.NestedString(list.Items[i].Object, "status", "phase")
				message, _, _ = unstructured.NestedString(list.Items[i].Object, "status", "message")
			}
		}
		return phase, message
	}
}

func Test_Filter_KeepsReservedDevicesForTheOwner(t *testing.T) {
	owner, other, small := asking("owner", 0, 6000), asking("other", 1000, 4000), asking("small", 0, 2000)
	s := nominationScheduler(t, owner, other, small)
	withReservations(t, s, reserving("r", "owner", 6000))

	assert.Assert(t, !filterOn(t, s, other, moveNodeX), "2192 MiB are left next to the reservation")
	assert.Assert(t, filterOn(t, s, small, moveNodeX), "what is not reserved stays free")
	assert.Assert(t, filterOn(t, s, owner, moveNodeX), "the owner gets the devices, and they count once")
	assert.Assert(t, !filterOn(t, s, other, moveNodeX))
	assert.Equal(t, gpuUsedWith(t, s, other), int64(8000), "owner and small, without the reservation")
}

func Test_Filter_IgnoresAnExpiredReservation(t *testing.T) {
	other := asking("other", 0, 4000)
	s := nominationScheduler(t, other)
	r := reserving("r", "owner", 6000)
	r.CreationTimestamp = metav1.NewTime(time.Now().Add(-61 * time.Second))
	withReservations(t, s, r)
	assert.Assert(t, filterOn(t, s, other, moveNodeX))
}

func Test_Filter_ReservationTakesOverAShare(t *testing.T) {
	other := asking("other", 0, 3000)
	s := nominationScheduler(t, other)
	leaving := holding(trackedOn(moveNodeX, "leaving", 0), 4000)
	track(t, s, leaving)
	sync := withReservations(t, s, reserving("r", "owner", 6000, "leaving"))

	phase, message := sync("r")
	assert.Equal(t, phase, reservationHeld, message)
	assert.Equal(t, gpuUsedWith(t, s, other), int64(6000), "the share of the running pod counts once")
	s.podManager.DelPod(leaving.Pod)
	assert.Equal(t, gpuUsedWith(t, s, other), int64(6000), "and stays held when the pod is gone")
	assert.Assert(t, !filterOn(t, s, other, moveNodeX))
}

// gpuUsedWith returns the memory in use on the GPU of node-x as Filter sees it
// for pod.
func gpuUsedWith(t *testing.T, s *Scheduler, pod *corev1.Pod) int64 {
	t.Helper()
	usage, _, _, err := s.nodesUsageFrom(&[]string{moveNodeX}, pod, append(s.podManager.ListPodsInfo(), s.reservedFrom(pod, nil)...), nil)
	assert.NilError(t, err)
	return (*usage)[moveNodeX].Devices.DeviceLists[0].Device.Usedmem
}

func Test_syncReservations(t *testing.T) {
	bound := asking("bound", 0, 1000)
	bound.Spec.NodeName = moveNodeY
	expired := reserving("r", "owner", 1000)
	expired.CreationTimestamp = metav1.NewTime(time.Now().Add(-61 * time.Second))
	unknown := reserving("r", "owner", 1000)
	unknown.Spec.Devices[0].UUID = "GPU-x"
	all := reserving("r", "owner", 1000)
	all.Spec.Devices[0].Cores = 100
	for name, test := range map[string]struct {
		r              *gpuReservation
		phase, message string
	}{
		"fits":                    {reserving("r", "owner", 5192), reservationHeld, ""},
		"no room":                 {reserving("r", "owner", 5193), reservationReleased, "GPU " + reservedGPU + " has no room"},
		"room after the takeover": {reserving("r", "owner", 8192, "running"), reservationHeld, ""},
		"all cores, GPU shared":   {all, reservationReleased, "GPU " + reservedGPU + " has no room"},
		"expired":                 {expired, reservationReleased, "the time limit has passed"},
		"owner runs":              {reserving("r", "bound", 1000), reservationReleased, "pod bound runs on node " + moveNodeY},
		"unknown GPU":             {unknown, reservationReleased, "node " + moveNodeX + " has no NVIDIA GPU GPU-x"},
	} {
		t.Run(name, func(t *testing.T) {
			s := nominationScheduler(t, bound)
			track(t, s, holding(trackedOn(moveNodeX, "running", 0), 3000))
			phase, message := withReservations(t, s, test.r)("r")
			assert.Equal(t, phase, test.phase, message)
			assert.Equal(t, message, test.message)
		})
	}

	t.Run("two that do not fit together", func(t *testing.T) {
		s := nominationScheduler(t)
		first, second := reserving("b", "owner", 5000), reserving("a", "another", 5000)
		first.CreationTimestamp = metav1.NewTime(time.Now().Add(-10 * time.Second))
		sync := withReservations(t, s, second, first)
		phase, _ := sync("b")
		assert.Equal(t, phase, reservationHeld, "the older one is held")
		phase, _ = sync("a")
		assert.Equal(t, phase, reservationReleased)
		assert.Equal(t, gpuUsedWith(t, s, asking("other", 0, 1)), int64(5000), "a released one holds nothing")
	})
}

// A podUID reservation names a pod that exists, so once that pod is deleted
// nothing can use the reservation and it is released before its TTL.
func Test_syncReservations_ReleasesWhenTheOwnerIsDeleted(t *testing.T) {
	owner, other := asking("owner", 0, 6000), asking("other", 0, 4000)
	s := nominationScheduler(t, owner, other)
	sync := withReservations(t, s, reserving("r", "owner", 6000), reserving("kept", "someone", 1000))

	phase, message := sync("r")
	assert.Equal(t, phase, reservationHeld, message)
	assert.Assert(t, !filterOn(t, s, other, moveNodeX), "the reservation holds 6000 MiB")

	s.onDelPod(owner)
	assert.Assert(t, filterOn(t, s, other, moveNodeX), "the GPU is free before the release is written")
	phase, message = sync("r")
	assert.Equal(t, phase, reservationReleased)
	assert.Equal(t, message, "pod owner was deleted")
	phase, message = sync("kept")
	assert.Equal(t, phase, reservationHeld, "a reservation for another pod stays: %s", message)
}

// A relist can fold a pod deletion and same-name recreation into one update.
// A podUID reservation names the deleted UID, so the update must still release
// it while leaving reservations for other UIDs and podSelector reservations
// untouched.
func Test_syncReservations_ReleasesWhenTheOwnerIsRecreatedInRelist(t *testing.T) {
	owner := asking("owner", 0, 6000)
	replacement := owner.DeepCopy()
	replacement.UID = "owner-recreated"
	other := asking("other", 0, 4000)
	s := nominationScheduler(t, owner, other)

	selectorRes := reserving("selector", "", 1000)
	selectorRes.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "owner"}}
	sync := withReservations(t, s, reserving("r", "owner", 6000), reserving("kept", "someone", 1000), selectorRes)

	phase, message := sync("r")
	assert.Equal(t, phase, reservationHeld, message)
	assert.Assert(t, !filterOn(t, s, other, moveNodeX), "the reservation holds 6000 MiB")

	s.onUpdatePod(owner, replacement)
	assert.Assert(t, filterOn(t, s, other, moveNodeX), "the GPU is free before the release is written")
	phase, message = sync("r")
	assert.Equal(t, phase, reservationReleased)
	assert.Equal(t, message, "pod owner was deleted")
	phase, message = sync("kept")
	assert.Equal(t, phase, reservationHeld, "a reservation for another pod stays: %s", message)
	phase, message = sync("selector")
	assert.Equal(t, phase, reservationHeld, "a podSelector reservation stays: %s", message)
}

// Pod events start before the reservation informer, so a deletion in between
// still counts.
func Test_syncReservations_ReleasesWhenTheOwnerIsDeletedBeforeTheInformer(t *testing.T) {
	owner := asking("owner", 0, 6000)
	s := nominationScheduler(t, owner)
	enableReservations(t)
	s.onDelPod(owner)
	sync := withReservations(t, s, reserving("r", "owner", 6000))
	phase, message := sync("r")
	assert.Equal(t, phase, reservationReleased)
	assert.Equal(t, message, "pod owner was deleted")
}

func Test_deletedOwners_ForgetsAfterTheLongestTTL(t *testing.T) {
	var d deletedOwners
	start := time.Now()
	d.add("old", start)
	d.prune(start.Add(maxReservationTTL))
	assert.Assert(t, d.has("old"), "kept for the longest TTL")
	d.prune(start.Add(maxReservationTTL + time.Second))
	assert.Assert(t, !d.has("old"))
}

// Released is final, so nothing is judged before the devices are known.
func Test_syncReservations_WaitsForTheDevices(t *testing.T) {
	s := nominationScheduler(t)
	sync := withReservations(t, s, reserving("r", "owner", 6000))
	s.synced.Store(false)
	phase, message := sync("r")
	assert.Equal(t, phase+message, "")
	s.synced.Store(true)
	phase, message = sync("r")
	assert.Equal(t, phase, reservationHeld, message)
}

func Test_syncReservations_TakesAShareOverOnce(t *testing.T) {
	s := nominationScheduler(t)
	track(t, s, holding(trackedOn(moveNodeX, "leaving", 0), 6000))
	first := reserving("a", "owner", 6000, "leaving")
	first.CreationTimestamp = metav1.NewTime(time.Now().Add(-10 * time.Second))
	sync := withReservations(t, s, first, reserving("b", "another", 6000, "leaving"))
	phase, message := sync("a")
	assert.Equal(t, phase, reservationHeld, message)
	phase, _ = sync("b")
	assert.Equal(t, phase, reservationReleased)
}

// Between Filter and Bind the owner has devices and no node.
func Test_syncReservations_CountsAnOwnerOnce(t *testing.T) {
	owner := asking("owner", 0, 6000)
	s := nominationScheduler(t, owner)
	first := reserving("a", "owner", 6000)
	first.Status.Phase = reservationHeld
	sync := withReservations(t, s, first, reserving("b", "another", 2000))
	assert.Assert(t, filterOn(t, s, owner, moveNodeX))
	phase, message := sync("b")
	assert.Equal(t, phase, reservationHeld, message)
}

func Test_syncReservations_WaitsWhileTheOwnerIsNotBound(t *testing.T) {
	owner := asking("owner", 0, 6000)
	s := nominationScheduler(t, owner)
	sync := withReservations(t, s, reserving("r", "owner", 6000))
	assert.Assert(t, filterOn(t, s, owner, moveNodeX))
	phase, message := sync("r")
	assert.Equal(t, phase+message, "", "not judged next to the devices of its owner")
	s.podManager.DelPod(owner)
	phase, message = sync("r")
	assert.Equal(t, phase, reservationHeld, message)
}

func Test_syncReservations_RefusesMigAndMps(t *testing.T) {
	for _, mode := range []string{nvidia.MigMode, nvidia.MpsMode} {
		s := nominationScheduler(t)
		info := testNodeInfo(moveNodeX, 1)
		info.Devices[nvidia.NvidiaGPUDevice][0].Mode = mode
		s.addNode(moveNodeX, info)
		phase, message := withReservations(t, s, reserving("r", "owner", 1000))("r")
		assert.Equal(t, phase, reservationReleased)
		assert.Equal(t, message, "GPU "+reservedGPU+" is in "+mode+" mode")
	}
}

func Test_syncReservations_RefusesCordonedGPU(t *testing.T) {
	t.Run("cordoned on cached node", func(t *testing.T) {
		s := nominationScheduler(t)
		info := testNodeInfo(moveNodeX, 1)
		info.Node.Annotations = map[string]string{common.DeviceCordonAnnotation: reservedGPU}
		s.addNode(moveNodeX, info)
		phase, message := withReservations(t, s, reserving("r", "owner", 1000))("r")
		assert.Equal(t, phase, reservationReleased)
		assert.Equal(t, message, "GPU "+reservedGPU+" is cordoned")
	})

	t.Run("cordoned on live node lister", func(t *testing.T) {
		s := nominationScheduler(t)
		nodeIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		assert.NilError(t, nodeIndexer.Add(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        moveNodeX,
				Annotations: map[string]string{common.DeviceCordonAnnotation: reservedGPU},
			},
		}))
		s.nodeLister = corelisters.NewNodeLister(nodeIndexer)
		phase, message := withReservations(t, s, reserving("r", "owner", 1000))("r")
		assert.Equal(t, phase, reservationReleased)
		assert.Equal(t, message, "GPU "+reservedGPU+" is cordoned")
	})

	t.Run("different GPU cordoned still holds reservation", func(t *testing.T) {
		s := nominationScheduler(t)
		info := testNodeInfo(moveNodeX, 2)
		info.Node.Annotations = map[string]string{common.DeviceCordonAnnotation: moveNodeX + "-gpu-1"}
		s.addNode(moveNodeX, info)
		phase, message := withReservations(t, s, reserving("r", "owner", 1000))("r")
		assert.Equal(t, phase, reservationHeld, message)
	})
}

// planned gives pod a preemption plan for the GPU of node X.
func planned(s *Scheduler, pod *corev1.Pod, mem, slots int64) {
	pod.Status.NominatedNodeName = moveNodeX
	devices := device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: reservedGPU, Type: nvidia.NvidiaGPUDevice, Usedmem: mem, Slots: slots}}}}
	s.preemptionPlans = map[k8stypes.UID]*preemptionPlan{pod.UID: {pod: pod, at: time.Now(), nodes: map[string]plannedDevices{moveNodeX: {devices: devices, rawDevices: devices}}}}
}

// A pod can have a preemption plan and a reservation for the same devices.
func Test_nominatedReservations_CountAReservedPlanOnce(t *testing.T) {
	owner, other := asking("owner", 1000, 4500), asking("other", 0, 2000)
	s := nominationScheduler(t, owner, other)
	planned(s, owner, 4500, 1)
	sync := withReservations(t, s, reserving("r", "owner", 4500))
	phase, message := sync("r")
	assert.Equal(t, phase, reservationHeld, message)
	assert.Equal(t, len(s.nominatedReservations(other)), 0)
	planned(s, owner, 4501, 1)
	assert.Equal(t, len(s.nominatedReservations(other)), 1, "the reservation does not hold all the memory")
	planned(s, owner, 4500, 2)
	assert.Equal(t, len(s.nominatedReservations(other)), 1, "the reservation holds one slot")
}

func Test_syncReservations_KeepsThePlanOfALaterReservation(t *testing.T) {
	owner := asking("owner", 1000, 6000)
	s := nominationScheduler(t, owner)
	planned(s, owner, 6000, 1)
	first := reserving("b", "another", 4000)
	first.CreationTimestamp = metav1.NewTime(time.Now().Add(-10 * time.Second))
	sync := withReservations(t, s, first, reserving("a", "owner", 6000))
	phase, _ := sync("b")
	assert.Equal(t, phase, reservationReleased)
	phase, message := sync("a")
	assert.Equal(t, phase, reservationHeld, message)
}

func Test_startReservations(t *testing.T) {
	other := asking("other", 0, 4000)
	s := nominationScheduler(t, other)
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(reserving("r", "owner", 6000))
	assert.NilError(t, err)
	obj := &unstructured.Unstructured{Object: content}
	obj.SetGroupVersionKind(gpuReservations.GroupVersion().WithKind("GPUReservation"))
	s.stopCh = make(chan struct{})
	defer close(s.stopCh)
	s.synced.Store(true)
	assert.NilError(t, s.startReservations(fake.NewSimpleDynamicClient(runtime.NewScheme(), obj)))
	assert.Assert(t, !filterOn(t, s, other, moveNodeX), "counted as soon as it has started")
	for range 50 {
		got, err := s.dynamicClient.Resource(gpuReservations).Namespace("default").Get(context.Background(), "r", metav1.GetOptions{})
		assert.NilError(t, err)
		if phase, _, _ := unstructured.NestedString(got.Object, "status", "phase"); phase == reservationHeld {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("not held in time")
}

func Test_gpuReservation_owns(t *testing.T) {
	r := reserving("r", "", 1000)
	r.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "a"}}
	pod := func(change func(*corev1.Pod)) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Labels: map[string]string{"app": "a"}, CreationTimestamp: r.CreationTimestamp}}
		change(p)
		return p
	}
	assert.Assert(t, r.owns(pod(func(*corev1.Pod) {})))
	assert.Assert(t, !r.owns(pod(func(p *corev1.Pod) { p.Labels["app"] = "b" })))
	assert.Assert(t, !r.owns(pod(func(p *corev1.Pod) { p.Namespace = "other" })))
	assert.Assert(t, !r.owns(pod(func(p *corev1.Pod) {
		p.CreationTimestamp = metav1.NewTime(r.CreationTimestamp.Add(-time.Minute))
	})), "a replica that was there before is not the pod to come")
	r.Spec.PodSelector = &metav1.LabelSelector{}
	assert.Assert(t, !r.owns(pod(func(*corev1.Pod) {})), "an empty selector is no owner")
}

// A preemption cannot evict its way into what is reserved for another pod.
func Test_Preempt_LeavesReservedDevices(t *testing.T) {
	high := asking("high", 1000, 4000)
	s := nominationScheduler(t, high)
	track(t, s, holding(trackedOn(moveNodeX, "low", 0), 2000))
	withReservations(t, s, reserving("r", "owner", 6000))
	res, err := s.Preempt(extenderv1.ExtenderPreemptionArgs{Pod: high, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{moveNodeX: {}}})
	assert.NilError(t, err)
	assert.Equal(t, len(res.NodeNameToMetaVictims), 0, "evicting low is not enough, so the node is left out")
}

// What a victim gives back can be reserved, then its eviction does not help.
func Test_Preempt_LeavesWhatAReservationTakesOver(t *testing.T) {
	high := asking("high", 1000, 4000)
	s := nominationScheduler(t, high)
	track(t, s, holding(trackedOn(moveNodeX, "low", 0), 6000))
	withReservations(t, s, reserving("r", "owner", 6000, "low"))
	res, err := s.Preempt(extenderv1.ExtenderPreemptionArgs{Pod: high, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{moveNodeX: {}}})
	assert.NilError(t, err)
	assert.Equal(t, len(res.NodeNameToMetaVictims), 0)
}

// A NUMA refit does not move a pod onto what is reserved for another one.
func Test_Refit_LeavesReservedDevices(t *testing.T) {
	s, _ := refitFixture(t, 40000)
	_, calls := stubRefitPatch(t, nil)
	r := reserving("r", "owner", 30000)
	r.Spec.NodeName, r.Spec.Devices[0].UUID = refitNode, "GPU-b"
	withReservations(t, s, r)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)

	assert.Equal(t, response.Succeeded, false)
	assert.Equal(t, *calls, 0)
}

// The nodes a gang search adds count reservations like the ones Filter was given.
func TestTopologyGangSearchNodesIncludesReservations(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = oldDevicesMap })
	device.DevicesMap = map[string]device.Devices{nvidia.NvidiaGPUDevice: &gangTestDevice{}}
	fabric := gangFabric()
	s := topologyTestScheduler(t, fabric)
	for _, node := range fabric {
		s.addNode(node.Name, &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {{ID: node.Name + "-dev", Count: 1, Devmem: 8000, Devcore: 100, Type: nvidia.NvidiaGPUDevice, Health: true}},
		}})
	}
	task := gangTestPod("task", 40)
	s.podLister = newTestPodLister(t, task)
	r := reserving("r", "owner", 6000)
	r.Spec.NodeName, r.Spec.Devices[0].UUID = "gang-b", "gang-b-dev"
	withReservations(t, s, r)

	anchor := s.GetNodes([]string{"gang-a"})["gang-a"]
	out := s.topologyGangSearchNodes(&topologyPlan{view: s.topologySnapshot()}, task, map[string]*NodeUsage{"gang-a": buildNodeUsage(anchor, task)}, 1)

	assert.Equal(t, out["gang-b"].Devices.DeviceLists[0].Device.Usedmem, int64(6000))
}

func Test_gpuReservation_podSelectorRequiresReservedDevice(t *testing.T) {
	r := reserving("r", "", 6000)
	r.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}
	match := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: "p", Labels: map[string]string{"app": "x"}, CreationTimestamp: r.CreationTimestamp}}

	assert.Assert(t, !r.consumed([]*device.PodInfo{{Pod: match, NodeID: "other-node", Devices: device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: reservedGPU}}}}}}))
	assert.Assert(t, !r.consumed([]*device.PodInfo{{Pod: match, NodeID: moveNodeX, Devices: device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "other-gpu"}}}}}}))
	assert.Assert(t, !r.consumed([]*device.PodInfo{{Pod: match, NodeID: moveNodeX}}))
	assert.Assert(t, r.consumed([]*device.PodInfo{{Pod: match, NodeID: moveNodeX, Devices: device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: reservedGPU}}}}}}))
}

// A podSelector that is empty or cannot be parsed selects no pod, so the reservation would
// hold the GPU back from every pod, its own included, until the time limit.
func Test_syncReservations_ReleasesAnInvalidPodSelector(t *testing.T) {
	for name, selector := range map[string]*metav1.LabelSelector{
		"operator in lower case": {MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "in", Values: []string{"x"}}}},
		"In without values":      {MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: metav1.LabelSelectorOpIn}}},
		"label value with space": {MatchLabels: map[string]string{"app": "x y"}},
		"empty":                  {},
	} {
		t.Run(name, func(t *testing.T) {
			r := reserving("r", "", 6000)
			r.Spec.PodSelector = selector
			owner := asking("owner", 0, 6000)
			owner.Labels = map[string]string{"app": "x"}
			owner.CreationTimestamp = r.CreationTimestamp
			s := nominationScheduler(t, owner)
			sync := withReservations(t, s, r)

			assert.Assert(t, filterOn(t, s, owner, moveNodeX), "the reservation holds nothing back")
			phase, message := sync("r")
			assert.Equal(t, phase, reservationReleased)
			assert.Assert(t, strings.Contains(message, "podSelector"), message)
		})
	}
}

func Test_syncReservations_PodSelectorKeepsReservationWhenOtherMatchingPodsPlaceElsewhere(t *testing.T) {
	r := reserving("r", "", 6000)
	r.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}

	first := asking("first", 0, 6000)
	first.Labels = map[string]string{"app": "x"}
	first.CreationTimestamp = r.CreationTimestamp

	noGPU := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "no-gpu", Namespace: "default", UID: "no-gpu", Labels: map[string]string{"app": "x"}, CreationTimestamp: r.CreationTimestamp},
		Spec:       corev1.PodSpec{NodeName: moveNodeX},
	}
	other := asking("other", 0, 6000)
	intended := asking("intended", 0, 6000)
	intended.Labels = map[string]string{"app": "x"}
	intended.CreationTimestamp = r.CreationTimestamp

	s := nominationScheduler(t, first, noGPU, other, intended)
	s.addNode("node-y", testNodeInfo("node-y", 1))
	sync := withReservations(t, s, r)

	assert.Assert(t, filterOn(t, s, first, "node-y"))
	phase, message := sync("r")
	assert.Equal(t, phase, reservationHeld, message)
	assert.Assert(t, !filterOn(t, s, other, moveNodeX), "reservation must still block unrelated pods")
	assert.Assert(t, filterOn(t, s, intended, moveNodeX), "intended matching pod should still fit on reserved node")
}

func Test_syncReservations_PodSelectorReleasesWhenMatchingPodBindsReservedDevice(t *testing.T) {
	r := reserving("r", "", 6000)
	r.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}

	bound := asking("bound", 0, 6000)
	bound.Labels = map[string]string{"app": "x"}
	bound.CreationTimestamp = r.CreationTimestamp
	bound.Spec.NodeName = moveNodeX
	bound.Annotations = device.EncodePodDevices(device.SupportDevices, device.PodDevices{
		nvidia.NvidiaGPUDevice: {{{UUID: reservedGPU, Type: nvidia.NvidiaGPUDevice, Usedmem: 6000}}},
	})

	s := nominationScheduler(t, bound)
	phase, _ := withReservations(t, s, r)("r")
	assert.Equal(t, phase, reservationReleased)
}

func Test_InspectReservedMemory(t *testing.T) {
	r := reserving("r", "owner", 6000)
	owner := asking("owner", 0, 6000)
	owner.CreationTimestamp = r.CreationTimestamp

	s := nominationScheduler(t, owner)
	sync := withReservations(t, s, r)

	phase, _ := sync("r")
	assert.Equal(t, phase, reservationHeld)

	// A scrape must not wait for Filter.
	s.allocLock.Lock()
	got := make(chan map[string]map[string]int64, 1)
	go func() { got <- s.InspectReservedMemory() }()
	select {
	case reserved := <-got:
		assert.DeepEqual(t, reserved, map[string]map[string]int64{moveNodeX: {reservedGPU: 6000}})
	case <-time.After(10 * time.Second):
		t.Error("InspectReservedMemory waits for allocLock")
	}
	s.allocLock.Unlock()

	// Once the owner pod binds, the reservation is released and no longer counted.
	owner.Spec.NodeName = moveNodeX
	phase, _ = sync("r")
	assert.Equal(t, phase, reservationReleased)
	assert.Equal(t, len(s.InspectReservedMemory()), 0)
}

func Test_syncReservations_EmitsHeldAndReleasedEvents(t *testing.T) {
	r := reserving("r", "owner", 6000)
	owner := asking("owner", 0, 6000)
	owner.CreationTimestamp = r.CreationTimestamp

	s := nominationScheduler(t, owner)
	rec := record.NewFakeRecorder(10)
	s.eventRecorder = rec
	sync := withReservations(t, s, r)

	phase, _ := sync("r")
	assert.Equal(t, phase, reservationHeld)
	select {
	case ev := <-rec.Events:
		assert.Assert(t, strings.Contains(ev, EventReasonReservationHeld), ev)
	default:
		t.Fatal("expected ReservationHeld event")
	}

	owner.Spec.NodeName = moveNodeX
	phase, _ = sync("r")
	assert.Equal(t, phase, reservationReleased)
	select {
	case ev := <-rec.Events:
		assert.Assert(t, strings.Contains(ev, EventReasonReservationReleased), ev)
	default:
		t.Fatal("expected ReservationReleased event")
	}
}

// What a pod in takesOver still uses counts as allocated, so not as reserved.
func Test_InspectReservedMemory_LeavesOutTakesOver(t *testing.T) {
	s := nominationScheduler(t)
	track(t, s, holding(trackedOn(moveNodeX, "leaving", 0), 4000))
	phase, message := withReservations(t, s, reserving("r", "owner", 6000, "leaving"))("r")
	assert.Equal(t, phase, reservationHeld, message)
	assert.Equal(t, s.InspectReservedMemory()[moveNodeX][reservedGPU], int64(2000))
}
