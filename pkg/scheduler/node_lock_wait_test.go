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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	nodelockutil "github.com/Project-HAMi/HAMi/pkg/util/nodelock"
)

func lockBy(ns, name string, at time.Time) string {
	return at.UTC().Format(time.RFC3339) + nodelockutil.NodeLockSep + ns + nodelockutil.NodeLockSep + name
}

// setNodeLock changes the lock annotation of node1 through the API and waits
// until the scheduler's node cache shows it.
func setNodeLock(t *testing.T, s *Scheduler, value string) {
	t.Helper()
	ctx := context.Background()
	node, err := s.kubeClient.CoreV1().Nodes().Get(ctx, "node1", metav1.GetOptions{})
	require.NoError(t, err)
	if value == "" {
		delete(node.Annotations, nodelockutil.NodeLockKey)
	} else {
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[nodelockutil.NodeLockKey] = value
	}
	_, err = s.kubeClient.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		cached, err := s.nodeLister.Get("node1")
		return err == nil && cached.Annotations[nodelockutil.NodeLockKey] == value
	}, 2*time.Second, 5*time.Millisecond)
}

func addHolder(t *testing.T, s *Scheduler, name string, phase corev1.PodPhase) {
	t.Helper()
	holder := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Status:     corev1.PodStatus{Phase: phase},
	}
	_, err := s.kubeClient.CoreV1().Pods("default").Create(context.Background(), holder, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := s.podLister.Pods("default").Get(name)
		return err == nil
	}, 2*time.Second, 5*time.Millisecond)
}

// While the cached node shows the lock of another pending pod, Bind waits
// without asking the API again, and locks the node once the lock is gone.
func Test_Bind_WaitsOnTheCachedLockWithoutCallingTheAPI(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "waiter", Namespace: "default", UID: types.UID("uid-waiter")}}
	mock := &bindLockMockDevice{lockErr: errContention, lockErrOnce: true}
	s, args, cleanup := setupBindLockRetryTest(t, 5*time.Second, pod, mock)
	defer cleanup()
	addHolder(t, s, "holder", corev1.PodPending)
	setNodeLock(t, s, lockBy("default", "holder", time.Now()))

	done := make(chan *extenderv1.ExtenderBindingResult, 1)
	go func() {
		res, _ := s.Bind(args)
		done <- res
	}()

	time.Sleep(10 * nodeLockPollInterval)
	require.Equal(t, int32(1), mock.lockCalls.Load(), "Bind must not lock again while the cached lock is held")
	select {
	case <-done:
		t.Fatal("Bind returned while the node was still locked")
	default:
	}

	setNodeLock(t, s, "")
	select {
	case res := <-done:
		require.Empty(t, res.Error)
	case <-time.After(3 * time.Second):
		t.Fatal("Bind did not lock the node after the lock was released")
	}
	require.Equal(t, int32(2), mock.lockCalls.Load())
}

// A node that stays locked fails Bind once the wait times out, with a single
// call to LockNode.
func Test_Bind_CachedLockHeldUntilTimeout(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "waiter", Namespace: "default", UID: types.UID("uid-waiter")}}
	mock := &bindLockMockDevice{lockErr: errContention}
	s, args, cleanup := setupBindLockRetryTest(t, 300*time.Millisecond, pod, mock)
	defer cleanup()
	addHolder(t, s, "holder", corev1.PodPending)
	setNodeLock(t, s, lockBy("default", "holder", time.Now()))

	res, err := s.Bind(args)
	require.NoError(t, err)
	require.Contains(t, res.Error, "node lock contention")
	require.Equal(t, int32(1), mock.lockCalls.Load())
}

func Test_cachedNodeLockHeld(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "waiter", Namespace: "default", UID: types.UID("uid-waiter")}}
	s, _, cleanup := setupBindLockRetryTest(t, time.Second, pod, &bindLockMockDevice{})
	defer cleanup()
	addHolder(t, s, "pending", corev1.PodPending)
	addHolder(t, s, "unset", "")
	addHolder(t, s, "running", corev1.PodRunning)
	addHolder(t, s, "failed", corev1.PodFailed)

	now := time.Now()
	for _, tc := range []struct {
		name string
		lock string
		want bool
	}{
		{"no lock", "", false},
		{"pending holder", lockBy("default", "pending", now), true},
		{"holder without a phase", lockBy("default", "unset", now), true},
		{"running holder", lockBy("default", "running", now), false},
		{"failed holder", lockBy("default", "failed", now), false},
		{"holder not in the cache", lockBy("default", "gone", now), false},
		{"own lock", lockBy("default", "waiter", now), false},
		{"expired lock", lockBy("default", "pending", now.Add(-nodelockutil.NodeLockTimeout-time.Minute)), false},
		{"old lock without a pod", now.UTC().Format(time.RFC3339), true},
		{"malformed lock", "not,a,time", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setNodeLock(t, s, tc.lock)
			require.Equal(t, tc.want, s.cachedNodeLockHeld("node1", pod))
		})
	}
	require.False(t, s.cachedNodeLockHeld("missing-node", pod))
	require.False(t, (&Scheduler{}).cachedNodeLockHeld("node1", pod))
}

// Without a pod cache, the holder cannot be checked, so LockNode decides.
func Test_cachedNodeLockHeld_NoPodLister(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "node1",
		Annotations: map[string]string{nodelockutil.NodeLockKey: lockBy("default", "holder", time.Now())},
	}}
	factory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), time.Hour)
	require.NoError(t, factory.Core().V1().Nodes().Informer().GetIndexer().Add(node))
	s := &Scheduler{nodeLister: factory.Core().V1().Nodes().Lister()}
	require.False(t, s.cachedNodeLockHeld("node1", &corev1.Pod{}))
}
