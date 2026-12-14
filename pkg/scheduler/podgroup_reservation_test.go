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
	"encoding/json"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/leaderelection"
)

const gangNode = "gang-node"

// gangPod returns a PodGroup member that needs a whole GPU (all 8192 MiB of
// a testNodeInfo device), so one GPU fits exactly one member.
func gangPod(group string, i int) *corev1.Pod {
	name := fmt.Sprintf("%s-%d", group, i)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       k8stypes.UID(name + "-uid"),
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{util.PodGroupLabel: group},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"hami.io/gpu": *resource.NewQuantity(1, resource.BinarySI),
				moveMem:       *resource.NewQuantity(8192, resource.BinarySI),
			}},
		}}},
	}
}

// gangScheduler returns a scheduler with one node of gpus whole GPUs and the
// given pods stored in a fake API server.
func gangScheduler(t *testing.T, gpus int, pods ...*corev1.Pod) (*Scheduler, *fake.Clientset) {
	t.Helper()
	initMoveDevices(t)
	s := NewScheduler()
	s.quotaManager = &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}
	kubeClient := fake.NewClientset()
	oldClient := client.KubeClient
	client.KubeClient = kubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	s.kubeClient = kubeClient
	s.allocationCleanupBackoff = time.Millisecond
	s.addNode(gangNode, testNodeInfo(gangNode, gpus))
	seedPods(t, s, pods...)
	return s, kubeClient
}

// gangFilter runs Filter for pod and reports whether it reserved a GPU.
func gangFilter(t *testing.T, s *Scheduler, pod *corev1.Pod) bool {
	t.Helper()
	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{gangNode}})
	require.NoError(t, err)
	return res.NodeNames != nil && len(*res.NodeNames) == 1
}

// livePod returns the pod as the fake API server holds it.
func livePod(t *testing.T, kubeClient *fake.Clientset, pod *corev1.Pod) *corev1.Pod {
	t.Helper()
	live, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	return live
}

// storeVersion stores pod in the fake API server with resourceVersion rv,
// which the fake does not set itself, and returns it.
func storeVersion(t *testing.T, kubeClient *fake.Clientset, pod *corev1.Pod, rv string) *corev1.Pod {
	t.Helper()
	pod = pod.DeepCopy()
	pod.ResourceVersion = rv
	stored, err := kubeClient.CoreV1().Pods(pod.Namespace).Update(context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	return stored
}

// withSchedulingFailure returns pod as kube-scheduler leaves it after giving
// up a scheduling cycle, for example when a gang's Permit wait times out.
func withSchedulingFailure(pod *corev1.Pod, message string) *corev1.Pod {
	failed := pod.DeepCopy()
	failed.Status.Conditions = []corev1.PodCondition{{
		Type:               corev1.PodScheduled,
		Status:             corev1.ConditionFalse,
		Reason:             corev1.PodReasonUnschedulable,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}}
	return failed
}

// permitTimeout delivers the informer updates for pod: first HAMi's own
// Filter patch, then kube-scheduler's PodScheduled=False status.
func permitTimeout(t *testing.T, s *Scheduler, kubeClient *fake.Clientset, pod *corev1.Pod) {
	t.Helper()
	patched := livePod(t, kubeClient, pod)
	s.onUpdatePod(pod, patched)
	s.onUpdatePod(patched, withSchedulingFailure(patched, "rejected due to timeout after waiting 1m0s at plugin Coscheduling"))
}

// TestPodGroupDeadlockReleasesReservationsOnPermitTimeout is the regression
// test for #3484. Two gangs of four split a 4-GPU node two and two. When
// kube-scheduler gives up gang B at Permit, HAMi must release B's GPUs so
// gang A can finish; before the fix they stayed reserved until each B pod
// was filtered again or deleted.
func TestPodGroupDeadlockReleasesReservationsOnPermitTimeout(t *testing.T) {
	var a, b []*corev1.Pod
	for i := 1; i <= 4; i++ {
		a = append(a, gangPod("job-a", i))
		b = append(b, gangPod("job-b", i))
	}
	s, kubeClient := gangScheduler(t, 4, append(append([]*corev1.Pod{}, a...), b...)...)

	// Queue order A1, B1, A2, B2: each gang holds half the node.
	for i := range 2 {
		require.True(t, gangFilter(t, s, a[i]), "a%d", i+1)
		require.True(t, gangFilter(t, s, b[i]), "b%d", i+1)
	}
	require.False(t, gangFilter(t, s, a[2]), "the node is full, a3 must not fit yet")

	// Gang B times out at Permit and is sent back to the queue.
	for i := range 2 {
		permitTimeout(t, s, kubeClient, b[i])
	}

	for i := 2; i < 4; i++ {
		require.True(t, gangFilter(t, s, a[i]), "a%d must fit once gang B released its GPUs", i+1)
	}
	for i := range 2 {
		_, held := s.podManager.GetPod(b[i])
		require.False(t, held, "b%d must not hold a reservation", i+1)
	}
}

// TestReleasedReservationIsNotAddedBack checks that later informer events for
// a released pod, which still carries the old annotations, do not count its
// GPU again.
func TestReleasedReservationIsNotAddedBack(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, s, pod))
	permitTimeout(t, s, kubeClient, pod)

	failed := withSchedulingFailure(livePod(t, kubeClient, pod), "timeout")
	relabeled := failed.DeepCopy()
	relabeled.Labels["touched"] = "true"
	s.onUpdatePod(failed, relabeled)
	s.onAddPod(relabeled) // as a restarted informer replays it

	_, held := s.podManager.GetPod(pod)
	require.False(t, held)
	other := gangPod("other", 1)
	seedPods(t, s, other)
	require.True(t, gangFilter(t, s, other), "the released GPU must be free")
}

// TestResyncDoesNotReleaseReservation checks that an update where the
// PodScheduled condition did not change, as on a resync, keeps the
// reservation of a pod waiting at Permit.
func TestResyncDoesNotReleaseReservation(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	// An earlier cycle failed before HAMi reserved anything.
	earlier := withSchedulingFailure(pod, "waiting for the gang")
	require.True(t, gangFilter(t, s, pod))
	patched := livePod(t, kubeClient, pod)
	patched.Status = earlier.Status
	s.onUpdatePod(patched, patched.DeepCopy())

	_, held := s.podManager.GetPod(pod)
	require.True(t, held, "an unchanged condition is not a new failure")
}

// TestBoundOrAllocatingPodIsNotReleased checks that a reservation is kept
// once the pod is bound or Bind has started allocating it.
func TestBoundOrAllocatingPodIsNotReleased(t *testing.T) {
	for name, mutate := range map[string]func(*corev1.Pod){
		"bound":      func(p *corev1.Pod) { p.Spec.NodeName = gangNode },
		"allocating": func(p *corev1.Pod) { p.Annotations[util.DeviceBindPhase] = util.DeviceBindAllocating },
	} {
		t.Run(name, func(t *testing.T) {
			pod := gangPod("job", 1)
			s, kubeClient := gangScheduler(t, 1, pod)
			require.True(t, gangFilter(t, s, pod))
			patched := livePod(t, kubeClient, pod)
			mutate(patched)
			s.onUpdatePod(pod, patched)
			s.onUpdatePod(patched, withSchedulingFailure(patched, "bind failed"))

			_, held := s.podManager.GetPod(pod)
			require.True(t, held)
		})
	}
}

// TestRefilterAfterReleaseReservesAgain checks that the next Filter of a
// released pod reserves and counts its GPU again.
func TestRefilterAfterReleaseReservesAgain(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, s, pod))
	permitTimeout(t, s, kubeClient, pod)

	// Assigned time has a one-second resolution; a new Filter in the same
	// second must still win over the released allocation.
	require.True(t, gangFilter(t, s, pod))
	_, held := s.podManager.GetPod(pod)
	require.True(t, held)
	refiltered := livePod(t, kubeClient, pod)
	resync := withSchedulingFailure(refiltered, "timeout")
	s.onUpdatePod(resync, resync.DeepCopy())
	_, held = s.podManager.GetPod(pod)
	require.True(t, held, "a resync after the new Filter must keep it")
	require.False(t, s.reservationReleased(refiltered))

	other := gangPod("other", 1)
	seedPods(t, s, other)
	require.False(t, gangFilter(t, s, other), "the GPU is reserved again")
}

// TestDeletedPodForgetsRelease checks that the release marker does not
// outlive the pod.
func TestDeletedPodForgetsRelease(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, s, pod))
	permitTimeout(t, s, kubeClient, pod)
	require.Len(t, s.releasedReservations, 1)

	s.onDelPod(livePod(t, kubeClient, pod))
	require.Empty(t, s.releasedReservations)
}

// TestReleaseOnUncachedReplica checks that a replica which never cached the
// reservation, like one started after the Filter, does not add it from the
// annotations once a failure is reported.
func TestReleaseOnUncachedReplica(t *testing.T) {
	pod := gangPod("job", 1)
	leader, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, leader, pod))
	patched := livePod(t, kubeClient, pod)

	standby := moveReplica(t)
	standby.addNode(gangNode, testNodeInfo(gangNode, 1))
	standby.onUpdatePod(patched, withSchedulingFailure(patched, "timeout"))
	_, held := standby.podManager.GetPod(pod)
	require.False(t, held)
	standby.onAddPod(withSchedulingFailure(patched, "timeout"))
	_, held = standby.podManager.GetPod(pod)
	require.False(t, held)
}

// TestFailureBeforeNewerFilterKeepsReservation checks that a failure report
// for an earlier cycle, delivered after a newer Filter on this replica that
// the informer does not show yet, does not release the newer reservation.
func TestFailureBeforeNewerFilterKeepsReservation(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)

	// Cycle A: Filter, and the informer shows its patch.
	require.True(t, gangFilter(t, s, pod))
	cycleA := livePod(t, kubeClient, pod)
	cycleA.Annotations[util.AssignedTimeAnnotations] = strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	_, err := kubeClient.CoreV1().Pods(cycleA.Namespace).Update(context.Background(), cycleA, metav1.UpdateOptions{})
	require.NoError(t, err)
	s.onUpdatePod(pod, cycleA)

	// Cycle B: a newer Filter whose patch the informer has not shown yet.
	require.True(t, gangFilter(t, s, pod))

	// The informer now delivers cycle A's failure.
	s.onUpdatePod(cycleA, withSchedulingFailure(cycleA, "cycle A failed"))
	_, held := s.podManager.GetPod(pod)
	require.True(t, held, "cycle B's reservation must survive cycle A's failure")
	require.Empty(t, s.releasedReservations)

	// Cycle B's own failure, which shows its patch, still releases it.
	cycleB := livePod(t, kubeClient, pod)
	s.onUpdatePod(cycleA, cycleB)
	s.onUpdatePod(cycleB, withSchedulingFailure(cycleB, "cycle B failed"))
	_, held = s.podManager.GetPod(pod)
	require.False(t, held)
}

// TestFailureInSameSecondKeepsNewerReservation checks that a delayed failure
// of cycle A does not release cycle B's reservation when B picked the same
// node and GPU in the same second, so that node, time and devices all match:
// only the allocation ID tells them apart.
func TestFailureInSameSecondKeepsNewerReservation(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)

	// Cycle A: Filter, and the informer shows its patch.
	require.True(t, gangFilter(t, s, pod))
	cycleA := livePod(t, kubeClient, pod)
	s.onUpdatePod(pod, cycleA)

	// Cycle B: a newer Filter on the same node and GPU, not shown yet.
	require.True(t, gangFilter(t, s, pod))
	written := s.filterWrites[pod.UID].annotations
	require.NotEqual(t, cycleA.Annotations[util.AllocationIDAnnotation], written[util.AllocationIDAnnotation])
	// Make cycle A look the same as B in everything but the ID.
	cycleA.Annotations[util.AssignedTimeAnnotations] = written[util.AssignedTimeAnnotations]
	for key, value := range written {
		if key != util.AllocationIDAnnotation {
			require.Equal(t, value, cycleA.Annotations[key], key)
		}
	}

	// The informer now delivers cycle A's failure.
	s.onUpdatePod(cycleA, withSchedulingFailure(cycleA, "cycle A failed"))
	_, held := s.podManager.GetPod(pod)
	require.True(t, held, "cycle B's reservation must survive cycle A's failure")
	require.Empty(t, s.releasedReservations)

	// A marker for cycle A does not match cycle B either.
	s.markReservationReleased(pod.UID, reservationKey(cycleA))
	require.False(t, s.reservationReleased(livePod(t, kubeClient, pod)))
	require.True(t, s.reservationReleased(cycleA))
}

// failPatches makes the first n pod patches fail as if the API server were
// unavailable, and reports how many patches were tried.
func failPatches(kubeClient *fake.Clientset, n int) *int {
	tried := 0
	kubeClient.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		tried++
		if tried <= n {
			return true, nil, apierrors.NewServiceUnavailable("unavailable")
		}
		return false, nil, nil
	})
	return &tried
}

// TestClearReleasedAllocationRetriesUntilDone checks that the cleanup keeps
// trying while the API server rejects it, more often than the three attempts
// it used to give up after, so that a restart afterwards does not count the
// released GPU again.
func TestClearReleasedAllocationRetriesUntilDone(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, s, pod))
	storeVersion(t, kubeClient, livePod(t, kubeClient, pod), "2")
	tried := failPatches(kubeClient, 5)
	permitTimeout(t, s, kubeClient, pod)
	s.allocationCleanups.Wait()
	require.Equal(t, 6, *tried)

	live := livePod(t, kubeClient, pod)
	require.NotContains(t, live.Annotations, util.AssignedNodeAnnotations)
	require.NotContains(t, live.Annotations, util.AllocationIDAnnotation)

	restarted := NewScheduler()
	restarted.quotaManager = &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}
	restarted.kubeClient = kubeClient
	restarted.addNode(gangNode, testNodeInfo(gangNode, 1))
	restarted.onAddPod(live)
	_, held := restarted.podManager.GetPod(pod)
	require.False(t, held)
	other := gangPod("other", 1)
	seedPods(t, restarted, other)
	require.True(t, gangFilter(t, restarted, other), "the released GPU must be free after a restart")
}

// TestClearReleasedAllocationStopsWithScheduler checks that a cleanup that
// keeps failing ends when the scheduler stops.
func TestClearReleasedAllocationStopsWithScheduler(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, s, pod))
	storeVersion(t, kubeClient, livePod(t, kubeClient, pod), "2")
	failPatches(kubeClient, 1<<30)
	permitTimeout(t, s, kubeClient, pod)

	s.Stop()
	done := make(chan struct{})
	go func() {
		s.allocationCleanups.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the cleanup did not stop with the scheduler")
	}
	require.Contains(t, livePod(t, kubeClient, pod).Annotations, util.AssignedNodeAnnotations)
}

// TestReleaseClearsAllocationForRestart checks that a release removes the
// allocation from the pod, so that a restarted scheduler, which has no
// in-memory marker, does not count the released GPU again.
func TestReleaseClearsAllocationForRestart(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, s, pod))
	storeVersion(t, kubeClient, livePod(t, kubeClient, pod), "2")
	permitTimeout(t, s, kubeClient, pod)
	s.allocationCleanups.Wait()

	live := livePod(t, kubeClient, pod)
	require.NotContains(t, live.Annotations, util.AssignedNodeAnnotations)
	require.NotContains(t, live.Annotations, util.AssignedTimeAnnotations)
	for _, key := range device.SupportDevices {
		require.NotContains(t, live.Annotations, key)
	}

	restarted := NewScheduler()
	restarted.quotaManager = &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}
	restarted.kubeClient = kubeClient
	restarted.addNode(gangNode, testNodeInfo(gangNode, 1))
	restarted.onAddPod(live) // the informer's initial sync
	_, held := restarted.podManager.GetPod(pod)
	require.False(t, held)
	other := gangPod("other", 1)
	seedPods(t, restarted, other)
	require.True(t, gangFilter(t, restarted, other), "the released GPU must be free after a restart")
}

// TestClearReleasedAllocationAfterUnrelatedUpdate checks that an update of the
// pod between the failure report and the cleanup, such as a label change, does
// not leave the released allocation on the pod for a restart to count again.
func TestClearReleasedAllocationAfterUnrelatedUpdate(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, s, pod))
	patched := storeVersion(t, kubeClient, livePod(t, kubeClient, pod), "2")
	s.onUpdatePod(pod, patched)

	relabeled := patched.DeepCopy()
	relabeled.Labels["touched"] = "true"
	storeVersion(t, kubeClient, relabeled, "3")
	// The informer delivers the failure before it shows the label update.
	s.onUpdatePod(patched, withSchedulingFailure(patched, "timeout"))
	s.allocationCleanups.Wait()

	live := livePod(t, kubeClient, pod)
	require.NotContains(t, live.Annotations, util.AssignedNodeAnnotations)
	require.NotContains(t, live.Annotations, util.AssignedTimeAnnotations)
	require.Equal(t, "true", live.Labels["touched"])
}

// TestClearReleasedAllocationKeepsNewerAllocation checks that the cleanup of a
// released allocation does not remove one that a later Filter wrote.
func TestClearReleasedAllocationKeepsNewerAllocation(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, s, pod))
	failed := withSchedulingFailure(storeVersion(t, kubeClient, livePod(t, kubeClient, pod), "2"), "timeout")

	// A later Filter in the same second writes the same node and time, so
	// only the resourceVersion tells the allocations apart.
	newer := storeVersion(t, kubeClient, livePod(t, kubeClient, pod), "3")

	s.clearReleasedAllocation(failed)
	s.allocationCleanups.Wait()
	require.Equal(t, newer.Annotations, livePod(t, kubeClient, pod).Annotations)
}

// TestStandbyDoesNotClearReleasedAllocation checks that only the leader writes
// the cleanup; a standby releases its own copy and keeps the marker.
func TestStandbyDoesNotClearReleasedAllocation(t *testing.T) {
	pod := gangPod("job", 1)
	s, kubeClient := gangScheduler(t, 1, pod)
	require.True(t, gangFilter(t, s, pod))
	s.leaderManager = leaderelection.NewDummyLeaderManager(false)
	permitTimeout(t, s, kubeClient, pod)
	s.allocationCleanups.Wait()

	_, held := s.podManager.GetPod(pod)
	require.False(t, held)
	require.Contains(t, livePod(t, kubeClient, pod).Annotations, util.AssignedNodeAnnotations)
}

func TestReleasedAllocationPatch(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "7", Annotations: map[string]string{
		util.AssignedNodeAnnotations: "node-1",
		util.AssignedTimeAnnotations: "100",
	}}}
	patch, err := releasedAllocationPatch(pod)
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"op":"test","path":"/metadata/resourceVersion","value":"7"},
		{"op":"test","path":"/metadata/annotations/hami.io~1vgpu-node","value":"node-1"},
		{"op":"test","path":"/metadata/annotations/hami.io~1vgpu-time","value":"100"},
		{"op":"remove","path":"/metadata/annotations/hami.io~1vgpu-node"},
		{"op":"remove","path":"/metadata/annotations/hami.io~1vgpu-time"}
	]`, string(patch))

	pod.Annotations[util.AllocationIDAnnotation] = "id-1"
	patch, err = releasedAllocationPatch(pod)
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"op":"test","path":"/metadata/resourceVersion","value":"7"},
		{"op":"test","path":"/metadata/annotations/hami.io~1vgpu-node","value":"node-1"},
		{"op":"test","path":"/metadata/annotations/hami.io~1vgpu-time","value":"100"},
		{"op":"test","path":"/metadata/annotations/hami.io~1vgpu-allocation-id","value":"id-1"},
		{"op":"remove","path":"/metadata/annotations/hami.io~1vgpu-node"},
		{"op":"remove","path":"/metadata/annotations/hami.io~1vgpu-time"},
		{"op":"remove","path":"/metadata/annotations/hami.io~1vgpu-allocation-id"}
	]`, string(patch))

	patch, err = releasedAllocationPatch(&corev1.Pod{})
	require.NoError(t, err)
	require.Nil(t, patch, "nothing to clear without an allocation")
}

// TestReleasedAllocationPatchEmptyID exercises a valid but empty annotation.
func TestReleasedAllocationPatchEmptyID(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "7", Annotations: map[string]string{
		util.AssignedNodeAnnotations: "node-1",
		util.AssignedTimeAnnotations: "100",
		util.AllocationIDAnnotation:  "",
	}}}
	raw, err := releasedAllocationPatch(pod)
	require.NoError(t, err)
	patch, err := jsonpatch.DecodePatch(raw)
	require.NoError(t, err)
	original, err := json.Marshal(pod)
	require.NoError(t, err)
	updated, err := patch.Apply(original)
	require.NoError(t, err)
	var got corev1.Pod
	require.NoError(t, json.Unmarshal(updated, &got))
	require.NotContains(t, got.Annotations, util.AssignedNodeAnnotations)
	require.NotContains(t, got.Annotations, util.AssignedTimeAnnotations)
	require.NotContains(t, got.Annotations, util.AllocationIDAnnotation)

	// A newer allocation must not be removed by an old cleanup patch.
	pod.Annotations[util.AllocationIDAnnotation] = "new-id"
	newer, err := json.Marshal(pod)
	require.NoError(t, err)
	_, err = patch.Apply(newer)
	require.Error(t, err)
}

func setupGangBindScheduler(t *testing.T, gpus int, pods ...*corev1.Pod) (*Scheduler, *fake.Clientset, informers.SharedInformerFactory) {
	t.Helper()
	s, kubeClient := gangScheduler(t, gpus, pods...)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: gangNode}}
	_, err := kubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	factory := informers.NewSharedInformerFactoryWithOptions(kubeClient, time.Hour)
	require.NoError(t, factory.Core().V1().Nodes().Informer().GetIndexer().Add(node))
	for _, p := range pods {
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Add(p))
	}
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	s.eventRecorder = record.NewFakeRecorder(10)
	return s, kubeClient, factory
}

func requireQuotaMemoryUsed(t *testing.T, s *Scheduler, namespace, resourceName string, want int64) {
	t.Helper()
	dq := s.quotaManager.GetResourceQuota()[namespace]
	if want == 0 && (dq == nil || (*dq)[resourceName] == nil) {
		return
	}
	require.NotNil(t, dq, "expected quota entry for namespace %q", namespace)
	require.NotNil(t, (*dq)[resourceName], "expected quota metric %q in namespace %q", resourceName, namespace)
	require.Equal(t, want, (*dq)[resourceName].Used)
}

func TestBuildBindPhaseCleanupPatch(t *testing.T) {
	base := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:             "pod-uid",
			ResourceVersion: "7",
			Annotations: map[string]string{
				util.AssignedNodeAnnotations: gangNode,
				util.DeviceBindPhase:         util.DeviceBindAllocating,
				util.BindTimeAnnotations:     "100",
			},
		},
	}

	raw, needed, err := buildBindPhaseCleanupPatch(base, "pod-uid", "100", true)
	require.NoError(t, err)
	require.True(t, needed)

	patch, err := jsonpatch.DecodePatch(raw)
	require.NoError(t, err)
	doc, err := json.Marshal(base)
	require.NoError(t, err)
	applied, err := patch.Apply(doc)
	require.NoError(t, err)
	var got corev1.Pod
	require.NoError(t, json.Unmarshal(applied, &got))
	require.NotContains(t, got.Annotations, util.DeviceBindPhase)
	require.NotContains(t, got.Annotations, util.BindTimeAnnotations)
	require.Equal(t, gangNode, got.Annotations[util.AssignedNodeAnnotations])

	// Concurrent bind or resourceVersion bump must reject the patch atomically.
	concurrentBound := base.DeepCopy()
	concurrentBound.ResourceVersion = "8"
	concurrentBound.Spec.NodeName = gangNode
	boundDoc, err := json.Marshal(concurrentBound)
	require.NoError(t, err)
	_, err = patch.Apply(boundDoc)
	require.Error(t, err)

	// GoogleTPU path sets bind-time without bind-phase.
	tpuPod := base.DeepCopy()
	delete(tpuPod.Annotations, util.DeviceBindPhase)
	rawTPU, needed, err := buildBindPhaseCleanupPatch(tpuPod, "pod-uid", "100", false)
	require.NoError(t, err)
	require.True(t, needed)
	patchTPU, err := jsonpatch.DecodePatch(rawTPU)
	require.NoError(t, err)
	tpuDoc, err := json.Marshal(tpuPod)
	require.NoError(t, err)
	appliedTPU, err := patchTPU.Apply(tpuDoc)
	require.NoError(t, err)
	var gotTPU corev1.Pod
	require.NoError(t, json.Unmarshal(appliedTPU, &gotTPU))
	require.NotContains(t, gotTPU.Annotations, util.BindTimeAnnotations)

	// Already bound, mismatched UID, superseded bind-time, or progressed phase must skip patching.
	boundPod := base.DeepCopy()
	boundPod.Spec.NodeName = gangNode
	_, needed, err = buildBindPhaseCleanupPatch(boundPod, "pod-uid", "100", true)
	require.NoError(t, err)
	require.False(t, needed)

	_, needed, err = buildBindPhaseCleanupPatch(base, "other-uid", "100", true)
	require.NoError(t, err)
	require.False(t, needed)

	_, needed, err = buildBindPhaseCleanupPatch(base, "pod-uid", "101", true)
	require.NoError(t, err)
	require.False(t, needed)

	succeeded := base.DeepCopy()
	succeeded.Annotations[util.DeviceBindPhase] = util.DeviceBindSuccess
	_, needed, err = buildBindPhaseCleanupPatch(succeeded, "pod-uid", "100", true)
	require.NoError(t, err)
	require.False(t, needed)
}

func TestBindFailureAfterPatchClearsBindPhaseAndReleasesReservation(t *testing.T) {
	podA := gangPod("job-a", 1)
	podB := gangPod("job-b", 1)
	s, kubeClient, factory := setupGangBindScheduler(t, 1, podA, podB)

	kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "binding" {
			return true, nil, apierrors.NewConflict(corev1.Resource("pods"), podA.Name, fmt.Errorf("node deleted"))
		}
		return false, nil, nil
	})

	require.True(t, gangFilter(t, s, podA), "podA should reserve the single GPU")
	requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 8192)

	patchedPodA := livePod(t, kubeClient, podA)
	require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(patchedPodA))

	res, err := s.Bind(extenderv1.ExtenderBindingArgs{
		PodName:      podA.Name,
		PodNamespace: podA.Namespace,
		PodUID:       podA.UID,
		Node:         gangNode,
	})
	require.NoError(t, err)
	require.Contains(t, res.Error, "node deleted")

	// DeviceBindPhase and BindTimeAnnotations must be cleared so kube-scheduler's
	// scheduling failure update can release podA's GPU and quota reservations
	// even if kube-scheduler makes no follow-up extender /filter call for podA.
	afterBind := livePod(t, kubeClient, podA)
	require.NotContains(t, afterBind.Annotations, util.DeviceBindPhase)
	require.NotContains(t, afterBind.Annotations, util.BindTimeAnnotations)

	permitTimeout(t, s, kubeClient, podA)

	_, stillHeld := s.podManager.GetPod(podA)
	require.False(t, stillHeld, "podA reservation must be released after failed Bind + scheduling failure")
	requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 0)
	require.True(t, gangFilter(t, s, podB), "podB must fit once podA's reservation is released")
}

func TestBindFailureAfterPatchRetriesTransientCleanup(t *testing.T) {
	t.Run("recovers from transient patch failure", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		podB := gangPod("job-b", 1)
		s, kubeClient, factory := setupGangBindScheduler(t, 1, podA, podB)

		kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() == "binding" {
				return true, nil, apierrors.NewInternalError(fmt.Errorf("bind failed"))
			}
			return false, nil, nil
		})
		var jsonPatchAttempts atomic.Int32
		kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			patchAction := action.(k8stesting.PatchAction)
			if patchAction.GetPatchType() == k8stypes.JSONPatchType && jsonPatchAttempts.Add(1) <= 2 {
				return true, nil, apierrors.NewServiceUnavailable("apiserver temporarily unavailable")
			}
			return false, nil, nil
		})

		require.True(t, gangFilter(t, s, podA))
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(livePod(t, kubeClient, podA)))

		res, err := s.Bind(extenderv1.ExtenderBindingArgs{
			PodName:      podA.Name,
			PodNamespace: podA.Namespace,
			PodUID:       podA.UID,
			Node:         gangNode,
		})
		require.NoError(t, err)
		require.Contains(t, res.Error, "bind failed")
		require.Equal(t, int32(3), jsonPatchAttempts.Load())

		afterBind := livePod(t, kubeClient, podA)
		require.NotContains(t, afterBind.Annotations, util.DeviceBindPhase)
		require.NotContains(t, afterBind.Annotations, util.BindTimeAnnotations)

		permitTimeout(t, s, kubeClient, podA)
		_, stillHeld := s.podManager.GetPod(podA)
		require.False(t, stillHeld)
		requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 0)
		require.True(t, gangFilter(t, s, podB))
	})

	t.Run("bounds retries on persistent cleanup failure", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		s, kubeClient, factory := setupGangBindScheduler(t, 1, podA)

		kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() == "binding" {
				return true, nil, apierrors.NewInternalError(fmt.Errorf("bind failed"))
			}
			return false, nil, nil
		})
		var jsonPatchAttempts atomic.Int32
		kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			patchAction := action.(k8stesting.PatchAction)
			if patchAction.GetPatchType() == k8stypes.JSONPatchType {
				jsonPatchAttempts.Add(1)
				return true, nil, apierrors.NewServiceUnavailable("persistent outage")
			}
			return false, nil, nil
		})

		require.True(t, gangFilter(t, s, podA))
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(livePod(t, kubeClient, podA)))

		res, err := s.Bind(extenderv1.ExtenderBindingArgs{
			PodName:      podA.Name,
			PodNamespace: podA.Namespace,
			PodUID:       podA.UID,
			Node:         gangNode,
		})
		require.NoError(t, err)
		require.Contains(t, res.Error, "bind failed")
		require.Equal(t, int32(bindPhaseCleanupAttempts), jsonPatchAttempts.Load())

		afterBind := livePod(t, kubeClient, podA)
		require.Equal(t, util.DeviceBindAllocating, afterBind.Annotations[util.DeviceBindPhase])
	})
}

func TestBindFailureAfterCommitPreservesBindPhaseAndReservation(t *testing.T) {
	t.Run("binding committed before error returned", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		s, kubeClient, factory := setupGangBindScheduler(t, 1, podA)
		stored := storeVersion(t, kubeClient, podA, "10")
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(stored))

		kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() == "binding" {
				obj, err := kubeClient.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), podA.Namespace, podA.Name)
				if err != nil {
					return true, nil, err
				}
				bound := obj.(*corev1.Pod).DeepCopy()
				bound.Spec.NodeName = gangNode
				bound.ResourceVersion = "11"
				if err := kubeClient.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), bound, podA.Namespace); err != nil {
					return true, nil, err
				}
				return true, nil, apierrors.NewTimeoutError("client timeout after apiserver commit", 1)
			}
			return false, nil, nil
		})
		var jsonPatchCalled atomic.Bool
		kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.PatchAction).GetPatchType() == k8stypes.JSONPatchType {
				jsonPatchCalled.Store(true)
			}
			return false, nil, nil
		})

		require.True(t, gangFilter(t, s, podA))
		requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 8192)
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(livePod(t, kubeClient, podA)))

		res, err := s.Bind(extenderv1.ExtenderBindingArgs{
			PodName:      podA.Name,
			PodNamespace: podA.Namespace,
			PodUID:       podA.UID,
			Node:         gangNode,
		})
		require.NoError(t, err)
		require.Contains(t, res.Error, "client timeout")
		require.False(t, jsonPatchCalled.Load(), "cleanup patch must not run when live pod is already bound")

		afterBind := livePod(t, kubeClient, podA)
		require.Equal(t, gangNode, afterBind.Spec.NodeName)
		require.Equal(t, util.DeviceBindAllocating, afterBind.Annotations[util.DeviceBindPhase])
		require.NotEmpty(t, afterBind.Annotations[util.BindTimeAnnotations])

		permitTimeout(t, s, kubeClient, podA)
		_, stillHeld := s.podManager.GetPod(podA)
		require.True(t, stillHeld, "committed pod must keep its device reservation")
		requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 8192)
	})

	t.Run("binding commits between Get and cleanup Patch", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		s, kubeClient, factory := setupGangBindScheduler(t, 1, podA)
		stored := storeVersion(t, kubeClient, podA, "20")
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(stored))

		kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() == "binding" {
				return true, nil, apierrors.NewInternalError(fmt.Errorf("transient error"))
			}
			return false, nil, nil
		})
		var jsonPatchAttempts atomic.Int32
		kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.PatchAction).GetPatchType() == k8stypes.JSONPatchType {
				if jsonPatchAttempts.Add(1) == 1 {
					// Simulate a concurrent Binding committing before the JSONPatch lands.
					obj, err := kubeClient.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), podA.Namespace, podA.Name)
					if err != nil {
						return true, nil, err
					}
					bound := obj.(*corev1.Pod).DeepCopy()
					bound.Spec.NodeName = gangNode
					bound.ResourceVersion = "21"
					if err := kubeClient.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), bound, podA.Namespace); err != nil {
						return true, nil, err
					}
				}
			}
			return false, nil, nil
		})

		require.True(t, gangFilter(t, s, podA))
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(livePod(t, kubeClient, podA)))

		res, err := s.Bind(extenderv1.ExtenderBindingArgs{
			PodName:      podA.Name,
			PodNamespace: podA.Namespace,
			PodUID:       podA.UID,
			Node:         gangNode,
		})
		require.NoError(t, err)
		require.Contains(t, res.Error, "transient error")
		require.Equal(t, int32(1), jsonPatchAttempts.Load(), "resourceVersion test must reject the patch and stop after Get sees bound pod")

		afterBind := livePod(t, kubeClient, podA)
		require.Equal(t, gangNode, afterBind.Spec.NodeName)
		require.Equal(t, util.DeviceBindAllocating, afterBind.Annotations[util.DeviceBindPhase])
		require.NotEmpty(t, afterBind.Annotations[util.BindTimeAnnotations])
	})
}

func TestFilterClearsStaleAllocatingBindPhase(t *testing.T) {
	t.Run("removes stale allocating and bind-time keys with JSON Patch", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		podA.Annotations = map[string]string{
			util.DeviceBindPhase:     util.DeviceBindAllocating,
			util.BindTimeAnnotations: "1716199327",
		}
		podB := gangPod("job-b", 1)
		s, kubeClient, _ := setupGangBindScheduler(t, 1, podA, podB)

		var sawJSONPatch atomic.Bool
		kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.PatchAction).GetPatchType() == k8stypes.JSONPatchType {
				sawJSONPatch.Store(true)
			}
			return false, nil, nil
		})

		require.True(t, gangFilter(t, s, podA))
		require.True(t, sawJSONPatch.Load(), "Filter must use JSON Patch to remove stale bind markers")
		requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 8192)

		filteredPod := livePod(t, kubeClient, podA)
		require.NotContains(t, filteredPod.Annotations, util.DeviceBindPhase)
		require.NotContains(t, filteredPod.Annotations, util.BindTimeAnnotations)
		require.Equal(t, gangNode, filteredPod.Labels[util.AssignedNodeAnnotations])

		// A subsequent Permit timeout must now release podA's reservation and quota
		// rather than being suppressed by the leftover allocating marker.
		permitTimeout(t, s, kubeClient, podA)
		_, stillHeld := s.podManager.GetPod(podA)
		require.False(t, stillHeld)
		requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 0)
		require.True(t, gangFilter(t, s, podB))
	})

	t.Run("removes stale bind-time on pod with nil labels even if concurrently deleted", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		podA.Labels = nil
		podA.Annotations = map[string]string{
			util.BindTimeAnnotations: "1716199327",
		}
		s, kubeClient, _ := setupGangBindScheduler(t, 1, podA)

		// Remove bind-time on the live API object while the cached pod still has it
		// to verify idempotent add+remove JSON Patch does not fail with missing path.
		kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.PatchAction).GetPatchType() == k8stypes.JSONPatchType {
				obj, err := kubeClient.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), podA.Namespace, podA.Name)
				if err == nil {
					cur := obj.(*corev1.Pod).DeepCopy()
					delete(cur.Annotations, util.BindTimeAnnotations)
					_ = kubeClient.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), cur, podA.Namespace)
				}
			}
			return false, nil, nil
		})

		require.True(t, gangFilter(t, s, podA))
		filteredPod := livePod(t, kubeClient, podA)
		require.NotContains(t, filteredPod.Annotations, util.BindTimeAnnotations)
		require.Equal(t, gangNode, filteredPod.Labels[util.AssignedNodeAnnotations])
	})
}

func TestBindFailureReleasesReservationWhenPodScheduledFalseArrivesBeforeCleanup(t *testing.T) {
	t.Run("Bind cleanup reconciles when PodScheduled=False arrived before cleanup finished", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		podB := gangPod("job-b", 1)
		s, kubeClient, factory := setupGangBindScheduler(t, 1, podA, podB)

		// Simulate kube-scheduler timing out the /bind extender call (e.g. 30s)
		// and writing PodScheduled=False while hami.io/bind-phase=allocating is
		// still present, before Bind's failure cleanup runs.
		kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "binding" {
				return false, nil, nil
			}
			obj, err := kubeClient.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), podA.Namespace, podA.Name)
			if err != nil {
				return true, nil, err
			}
			allocatingPod := obj.(*corev1.Pod).DeepCopy()
			failedPod := withSchedulingFailure(allocatingPod, "extender /bind timed out")
			if err := kubeClient.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), failedPod, podA.Namespace); err != nil {
				return true, nil, err
			}
			// Deliver the PodScheduled=False informer update while allocating is set;
			// HAMi must ignore it until Bind's cleanup confirms the pod is unbound.
			s.onUpdatePod(allocatingPod, failedPod)
			_, heldWhileAllocating := s.podManager.GetPod(podA)
			require.True(t, heldWhileAllocating, "reservation must stay held while allocating is still set")
			requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 8192)
			return true, nil, apierrors.NewTimeoutError("bind timed out", 1)
		})

		require.True(t, gangFilter(t, s, podA))
		requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 8192)
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(livePod(t, kubeClient, podA)))

		res, err := s.Bind(extenderv1.ExtenderBindingArgs{
			PodName:      podA.Name,
			PodNamespace: podA.Namespace,
			PodUID:       podA.UID,
			Node:         gangNode,
		})
		require.NoError(t, err)
		require.Contains(t, res.Error, "bind timed out")

		afterBind := livePod(t, kubeClient, podA)
		require.NotContains(t, afterBind.Annotations, util.DeviceBindPhase)
		require.NotContains(t, afterBind.Annotations, util.BindTimeAnnotations)

		// Even without any further PodScheduled=False status update or Filter retry,
		// both podManager and quotaManager reservations must now be released.
		_, stillHeld := s.podManager.GetPod(podA)
		require.False(t, stillHeld, "podA device reservation must be released after cleanup when PodScheduled=False came first")
		requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 0)
		require.True(t, gangFilter(t, s, podB), "podB must fit once podA's reservation is released")
	})

	t.Run("standby informer releases on allocating-to-cleared transition for same allocation only", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		s, kubeClient, _ := setupGangBindScheduler(t, 1, podA)
		require.True(t, gangFilter(t, s, podA))
		requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 8192)

		filtered := livePod(t, kubeClient, podA)
		allocatingFailed := withSchedulingFailure(filtered, "extender /bind timed out")
		allocatingFailed.Annotations[util.DeviceBindPhase] = util.DeviceBindAllocating
		allocatingFailed.Annotations[util.BindTimeAnnotations] = "100"

		// Informer saw PodScheduled=False while allocating was still set -> ignored.
		s.onUpdatePod(filtered, allocatingFailed)
		_, stillHeld := s.podManager.GetPod(podA)
		require.True(t, stillHeld)

		// A newer Filter clearing allocating with a different AllocationID must NOT release.
		refiltered := allocatingFailed.DeepCopy()
		delete(refiltered.Annotations, util.DeviceBindPhase)
		delete(refiltered.Annotations, util.BindTimeAnnotations)
		refiltered.Annotations[util.AllocationIDAnnotation] = "newer-allocation-id"
		require.False(t, bindCleanupRevealedFailure(allocatingFailed, refiltered))

		// Bind cleanup removing allocating on the SAME allocation must release both reservations.
		cleaned := allocatingFailed.DeepCopy()
		delete(cleaned.Annotations, util.DeviceBindPhase)
		delete(cleaned.Annotations, util.BindTimeAnnotations)
		s.onUpdatePod(allocatingFailed, cleaned)

		_, stillHeld = s.podManager.GetPod(podA)
		require.False(t, stillHeld)
		requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 0)
	})
}

func TestBindFailureReleasesNodeLockBeforeCleanupRetries(t *testing.T) {
	podA := gangPod("job-a", 1)
	s, kubeClient, factory := setupGangBindScheduler(t, 1, podA)

	var events []string
	oldDevices := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = oldDevices })
	mockDev := &transactionMockDevice{name: "lock-order", events: &events}

	require.True(t, gangFilter(t, s, podA))
	require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(livePod(t, kubeClient, podA)))

	// Install the lock-tracking mock after Filter so Bind exercises lock/release ordering.
	device.DevicesMap = map[string]device.Devices{"lock-order": mockDev}

	kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "binding" {
			return true, nil, apierrors.NewInternalError(fmt.Errorf("bind rejected"))
		}
		return false, nil, nil
	})
	kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.PatchAction).GetPatchType() == k8stypes.JSONPatchType {
			mockDev.mu.Lock()
			events = append(events, "cleanup-patch")
			mockDev.mu.Unlock()
		}
		return false, nil, nil
	})

	res, err := s.Bind(extenderv1.ExtenderBindingArgs{
		PodName:      podA.Name,
		PodNamespace: podA.Namespace,
		PodUID:       podA.UID,
		Node:         gangNode,
	})
	require.NoError(t, err)
	require.Contains(t, res.Error, "bind rejected")
	require.Equal(t, []string{"lock:lock-order", "release:lock-order", "cleanup-patch"}, events)
}

func TestBindFailureAmbiguousAnnotationPatchCleansUpCommittedMarkers(t *testing.T) {
	podA := gangPod("job-a", 1)
	podB := gangPod("job-b", 1)
	s, kubeClient, factory := setupGangBindScheduler(t, 1, podA, podB)

	require.True(t, gangFilter(t, s, podA))
	requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 8192)
	require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(livePod(t, kubeClient, podA)))

	// Simulate an ambiguous MergePatch where the API server commits allocating +
	// bind-time but returns a client timeout error to Bind.
	var mergeFailedOnce atomic.Bool
	kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pa := action.(k8stesting.PatchAction)
		if pa.GetPatchType() == k8stypes.MergePatchType && mergeFailedOnce.CompareAndSwap(false, true) {
			obj, err := kubeClient.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), podA.Namespace, podA.Name)
			if err != nil {
				return true, nil, err
			}
			var body struct {
				Metadata struct {
					Annotations map[string]string `json:"annotations"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(pa.GetPatch(), &body); err != nil {
				return true, nil, err
			}
			updated := obj.(*corev1.Pod).DeepCopy()
			if updated.Annotations == nil {
				updated.Annotations = map[string]string{}
			}
			for k, v := range body.Metadata.Annotations {
				updated.Annotations[k] = v
			}
			if err := kubeClient.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), updated, podA.Namespace); err != nil {
				return true, nil, err
			}
			return true, nil, apierrors.NewTimeoutError("patch response lost after commit", 1)
		}
		return false, nil, nil
	})

	res, err := s.Bind(extenderv1.ExtenderBindingArgs{
		PodName:      podA.Name,
		PodNamespace: podA.Namespace,
		PodUID:       podA.UID,
		Node:         gangNode,
	})
	require.NoError(t, err)
	require.Contains(t, res.Error, "patch response lost")

	afterBind := livePod(t, kubeClient, podA)
	require.NotContains(t, afterBind.Annotations, util.DeviceBindPhase)
	require.NotContains(t, afterBind.Annotations, util.BindTimeAnnotations)

	permitTimeout(t, s, kubeClient, podA)
	_, stillHeld := s.podManager.GetPod(podA)
	require.False(t, stillHeld)
	requireQuotaMemoryUsed(t, s, podA.Namespace, moveMem, 0)
	require.True(t, gangFilter(t, s, podB))
}

func TestBindFailureCleanupStopsOnNonTransientErrors(t *testing.T) {
	t.Run("stops on Forbidden during cleanup Patch", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		s, kubeClient, factory := setupGangBindScheduler(t, 1, podA)

		kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() == "binding" {
				return true, nil, apierrors.NewInternalError(fmt.Errorf("bind failed"))
			}
			return false, nil, nil
		})
		var jsonPatchAttempts atomic.Int32
		kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.PatchAction).GetPatchType() == k8stypes.JSONPatchType {
				jsonPatchAttempts.Add(1)
				return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), podA.Name, fmt.Errorf("rbac denied"))
			}
			return false, nil, nil
		})

		require.True(t, gangFilter(t, s, podA))
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(livePod(t, kubeClient, podA)))

		res, err := s.Bind(extenderv1.ExtenderBindingArgs{
			PodName:      podA.Name,
			PodNamespace: podA.Namespace,
			PodUID:       podA.UID,
			Node:         gangNode,
		})
		require.NoError(t, err)
		require.Contains(t, res.Error, "bind failed")
		require.Equal(t, int32(1), jsonPatchAttempts.Load(), "Forbidden must not be retried")
	})

	t.Run("stops on Forbidden during cleanup Get", func(t *testing.T) {
		podA := gangPod("job-a", 1)
		s, kubeClient, factory := setupGangBindScheduler(t, 1, podA)

		require.True(t, gangFilter(t, s, podA))
		require.NoError(t, factory.Core().V1().Pods().Informer().GetIndexer().Update(livePod(t, kubeClient, podA)))

		kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() == "binding" {
				return true, nil, apierrors.NewInternalError(fmt.Errorf("bind failed"))
			}
			return false, nil, nil
		})
		var getAttempts atomic.Int32
		kubeClient.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			getAttempts.Add(1)
			return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), podA.Name, fmt.Errorf("rbac denied"))
		})

		res, err := s.Bind(extenderv1.ExtenderBindingArgs{
			PodName:      podA.Name,
			PodNamespace: podA.Namespace,
			PodUID:       podA.UID,
			Node:         gangNode,
		})
		require.NoError(t, err)
		require.Contains(t, res.Error, "bind failed")
		require.Equal(t, int32(1), getAttempts.Load(), "Forbidden on Get must not be retried")
	})

	t.Run("classifies retryable vs non-transient API errors", func(t *testing.T) {
		require.False(t, isRetryableBindPhaseCleanupError(nil, false))
		require.False(t, isRetryableBindPhaseCleanupError(context.Canceled, true))
		require.False(t, isRetryableBindPhaseCleanupError(apierrors.NewNotFound(corev1.Resource("pods"), "p"), true))
		require.False(t, isRetryableBindPhaseCleanupError(apierrors.NewForbidden(corev1.Resource("pods"), "p", fmt.Errorf("denied")), true))
		require.False(t, isRetryableBindPhaseCleanupError(apierrors.NewBadRequest("bad"), true))
		require.False(t, isRetryableBindPhaseCleanupError(apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "p", nil), false))
		require.True(t, isRetryableBindPhaseCleanupError(apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "p", nil), true))
		require.True(t, isRetryableBindPhaseCleanupError(apierrors.NewConflict(corev1.Resource("pods"), "p", fmt.Errorf("rv")), true))
		require.True(t, isRetryableBindPhaseCleanupError(apierrors.NewServiceUnavailable("busy"), false))
	})
}
