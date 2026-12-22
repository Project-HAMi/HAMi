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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Test_updateSchedulerLabel_PatchErrorDoesNotExit verifies that a failing leader
// label patch is logged and does not terminate the scheduler. If updateSchedulerLabel
// still called klog.Fatalf, os.Exit would kill the test binary before the assertion,
// failing the whole package; reaching require.Positive proves it returned instead.
func Test_updateSchedulerLabel_PatchErrorDoesNotExit(t *testing.T) {
	const ns, name = "kube-system", "hami-scheduler-0"
	t.Setenv("POD_NAMESPACE", ns)
	t.Setenv("POD_NAME", name)

	// Leader pod with the component label but no role label, so the leader-patch branch runs.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      name,
		Namespace: ns,
		Labels:    map[string]string{util.HAMiComponentLabel: util.HAMiComponentScheduler},
	}}

	fakeClient := fake.NewClientset()
	var patched atomic.Int32
	fakeClient.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		patched.Add(1)
		return true, nil, fmt.Errorf("the server was unable to return a response in time")
	})
	origKubeClient := client.KubeClient
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = origKubeClient })

	s := NewScheduler()
	s.kubeClient = fakeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(fakeClient, 0)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	require.NoError(t, informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod))

	s.updateSchedulerLabel()

	require.Positive(t, patched.Load(), "the leader label patch should have been attempted")
}

// failingPodLister is a PodLister whose List always fails, used to exercise the
// list-error branch of updateSchedulerLabel.
type failingPodLister struct{ err error }

func (l failingPodLister) List(labels.Selector) ([]*corev1.Pod, error) { return nil, l.err }
func (l failingPodLister) Pods(string) listerscorev1.PodNamespaceLister {
	return failingPodNamespaceLister(l)
}

type failingPodNamespaceLister struct{ err error }

func (l failingPodNamespaceLister) List(labels.Selector) ([]*corev1.Pod, error) { return nil, l.err }
func (l failingPodNamespaceLister) Get(name string) (*corev1.Pod, error) {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}}, nil
}

// Test_updateSchedulerLabel_ListErrorDoesNotExit verifies that a failing pod
// list is logged and does not terminate the scheduler. Reaching the end of the
// test proves updateSchedulerLabel returned instead of calling os.Exit.
func Test_updateSchedulerLabel_ListErrorDoesNotExit(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "kube-system")
	t.Setenv("POD_NAME", "hami-scheduler-0")

	s := NewScheduler()
	s.podLister = failingPodLister{err: fmt.Errorf("the server was unable to return a response in time")}

	s.updateSchedulerLabel()
}

func TestUpdateSchedulerLabelIsolatesReleases(t *testing.T) {
	const ns = "default"
	t.Setenv("POD_NAMESPACE", ns)
	t.Setenv("POD_NAME", "leader")
	pod := func(name, instance string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{
			util.HAMiComponentLabel:      util.HAMiComponentScheduler,
			"app.kubernetes.io/instance": instance,
			util.HAMiRoleLabel:           util.HAMiRoleLabelValueLeader,
		}}}
	}
	leader, peer, other := pod("leader", "one"), pod("peer", "one"), pod("other", "two")
	leader.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	fakeClient := fake.NewClientset(leader, peer, other)
	origClient := client.KubeClient
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = origClient })
	s := NewScheduler()
	informer := informers.NewSharedInformerFactory(fakeClient, 0).Core().V1().Pods()
	for _, p := range []*corev1.Pod{leader, peer, other} {
		require.NoError(t, informer.Informer().GetIndexer().Add(p))
	}
	s.podLister = informer.Lister()
	s.updateSchedulerLabel()
	for name, want := range map[string]string{"leader": util.HAMiRoleLabelValueLeader, "peer": util.HAMiRoleLabelValueFollower, "other": util.HAMiRoleLabelValueLeader} {
		got, err := fakeClient.CoreV1().Pods(ns).Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, want, got.Labels[util.HAMiRoleLabel], name)
	}
}

// orderedPodLister lists its pods in a fixed order, so a test can put the old
// leader ahead of this pod the way an informer may.
type orderedPodLister []*corev1.Pod

func (l orderedPodLister) List(labels.Selector) ([]*corev1.Pod, error)  { return l, nil }
func (l orderedPodLister) Pods(string) listerscorev1.PodNamespaceLister { return l }
func (l orderedPodLister) Get(name string) (*corev1.Pod, error) {
	for _, p := range l {
		if p.Name == name {
			return p, nil
		}
	}
	return nil, fmt.Errorf("pod %s not found", name)
}

// leaderHandover starts a pod named "new" next to an old leader pod named
// "old", listed first, and records the pods updateSchedulerLabel patches.
func leaderHandover(t *testing.T, failPatchOf string, newReady bool) (*fake.Clientset, *[]string) {
	t.Helper()
	const ns = "hami-system"
	t.Setenv("POD_NAMESPACE", ns)
	t.Setenv("POD_NAME", "new")
	pod := func(name, role string) *corev1.Pod {
		podLabels := map[string]string{
			util.HAMiComponentLabel:      util.HAMiComponentScheduler,
			"app.kubernetes.io/instance": "hami",
		}
		if role != "" {
			podLabels[util.HAMiRoleLabel] = role
		}
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: podLabels}}
	}
	oldPod, newPod := pod("old", util.HAMiRoleLabelValueLeader), pod("new", "")
	if newReady {
		newPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	fakeClient := fake.NewClientset(oldPod, newPod)
	var patched []string
	fakeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch, ok := action.(k8stesting.PatchAction)
		require.True(t, ok)
		name := patch.GetName()
		patched = append(patched, name)
		if name == failPatchOf {
			return true, nil, fmt.Errorf("the server was unable to return a response in time")
		}
		return false, nil, nil
	})
	origClient := client.KubeClient
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = origClient })
	s := NewScheduler()
	s.podLister = orderedPodLister{oldPod, newPod}
	s.updateSchedulerLabel()
	return fakeClient, &patched
}

// The Service sends webhook calls to the pod labeled leader. Demoting the old
// leader first leaves the Service with no endpoint until the new pod is labeled.
func TestUpdateSchedulerLabelLabelsLeaderBeforeFollowers(t *testing.T) {
	fakeClient, patched := leaderHandover(t, "", true)
	require.Equal(t, []string{"new", "old"}, *patched)
	for name, want := range map[string]string{"new": util.HAMiRoleLabelValueLeader, "old": util.HAMiRoleLabelValueFollower} {
		got, err := fakeClient.CoreV1().Pods("hami-system").Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, want, got.Labels[util.HAMiRoleLabel], name)
	}
}

func TestUpdateSchedulerLabelKeepsOldLeaderWhenOwnPatchFails(t *testing.T) {
	fakeClient, patched := leaderHandover(t, "new", true)
	require.Equal(t, []string{"new"}, *patched)
	got, err := fakeClient.CoreV1().Pods("hami-system").Get(t.Context(), "old", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.HAMiRoleLabelValueLeader, got.Labels[util.HAMiRoleLabel])
}

// A pod that is not ready gets no traffic from the Service, so the old leader
// must keep its label until the new pod is ready.
func TestUpdateSchedulerLabelKeepsOldLeaderUntilReady(t *testing.T) {
	fakeClient, patched := leaderHandover(t, "", false)
	require.Equal(t, []string{"new"}, *patched)
	for name, want := range map[string]string{"new": util.HAMiRoleLabelValueLeader, "old": util.HAMiRoleLabelValueLeader} {
		got, err := fakeClient.CoreV1().Pods("hami-system").Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, want, got.Labels[util.HAMiRoleLabel], name)
	}
}

// With leaderElect false every pod treats itself as leader. A pod that is
// shutting down keeps running during its preStop sleep and must not take the
// leader label back from its replacement.
func TestUpdateSchedulerLabelSkipsTerminatingPod(t *testing.T) {
	const ns = "hami-system"
	t.Setenv("POD_NAMESPACE", ns)
	t.Setenv("POD_NAME", "old")
	pod := func(name, role string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{
				util.HAMiComponentLabel:      util.HAMiComponentScheduler,
				"app.kubernetes.io/instance": "hami",
				util.HAMiRoleLabel:           role,
			}},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
	}
	oldPod, newPod := pod("old", util.HAMiRoleLabelValueFollower), pod("new", util.HAMiRoleLabelValueLeader)
	now := metav1.Now()
	oldPod.DeletionTimestamp = &now
	fakeClient := fake.NewClientset(oldPod, newPod)
	var patched []string
	fakeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch, ok := action.(k8stesting.PatchAction)
		require.True(t, ok)
		patched = append(patched, patch.GetName())
		return false, nil, nil
	})
	origClient := client.KubeClient
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = origClient })
	s := NewScheduler()
	s.podLister = orderedPodLister{oldPod, newPod}
	s.updateSchedulerLabel()
	require.Empty(t, patched)
}
