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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// An annotation patch that never answers must not keep allocLock forever:
// every Filter, preemption and pod informer handler waits on that lock.
func Test_Filter_PatchTimeoutReleasesAllocLock(t *testing.T) {
	pod := asking("stuck", 10, 1000)
	s := nominationScheduler(t, pod)
	// A real client against a server that accepts the patch and never answers:
	// the fake clientset ignores contexts, so it cannot model a hung call.
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	hung, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	assert.NilError(t, err)
	oldClient := client.KubeClient
	client.KubeClient = hung
	t.Cleanup(func() { client.KubeClient = oldClient })

	previous := filterPatchTimeout
	filterPatchTimeout = 200 * time.Millisecond
	t.Cleanup(func() { filterPatchTimeout = previous })

	done := make(chan error, 1)
	go func() {
		_, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{moveNodeX}})
		done <- err
	}()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("Filter is still blocked on the annotation patch")
	}

	assert.Assert(t, s.allocLock.TryLock(), "allocLock is still held after the patch failed")
	s.allocLock.Unlock()

	_, cached := s.podManager.GetPod(pod)
	assert.Assert(t, !cached, "a failed patch must not leave the reservation cached")
}

// The server can still apply a patch after Filter stopped waiting for it. The
// patch must carry the resourceVersion Filter read, so a late one is rejected
// instead of overwriting what a retry wrote.
func Test_Filter_PatchIsConditionalOnResourceVersion(t *testing.T) {
	pod := asking("late", 10, 1000)
	pod.ResourceVersion = "42"
	s := nominationScheduler(t, pod)

	bodies := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- string(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Conflict","code":409}`))
	}))
	t.Cleanup(server.Close)
	conflicting, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	assert.NilError(t, err)
	oldClient := client.KubeClient
	client.KubeClient = conflicting
	t.Cleanup(func() { client.KubeClient = oldClient })

	_, err = s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{moveNodeX}})
	assert.Assert(t, apierrors.IsConflict(err), "got %v", err)
	assert.Assert(t, strings.Contains(<-bodies, `"resourceVersion":"42"`))

	_, cached := s.podManager.GetPod(pod)
	assert.Assert(t, !cached, "a rejected patch must not leave the reservation cached")
}

// Two Filter calls for one pod can read the same version before either takes
// allocLock, for example when kube-scheduler retries a call that timed out.
// The first one's patch lands and the second one's conflicts. The pod then
// still carries the first allocation, so its reservation must stay cached:
// otherwise its GPU looks free until the next resync.
func Test_Filter_ConflictKeepsTheEarlierReservation(t *testing.T) {
	pod := asking("retried", 10, 8000)
	pod.ResourceVersion = "42"
	other := asking("other", 10, 1000)
	s := nominationScheduler(t, pod, other)

	assert.Assert(t, filterOn(t, s, pod, moveNodeX), "the first call must reserve the GPU")
	first, ok := s.podManager.GetPod(pod)
	assert.Assert(t, ok)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Conflict","code":409}`))
	}))
	t.Cleanup(server.Close)
	conflicting, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	assert.NilError(t, err)
	fakeClient := client.KubeClient
	client.KubeClient = conflicting

	_, err = s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{moveNodeX}})
	assert.Assert(t, apierrors.IsConflict(err), "got %v", err)

	kept, ok := s.podManager.GetPod(pod)
	assert.Assert(t, ok, "the earlier reservation must stay cached")
	assert.DeepEqual(t, kept.Devices, first.Devices)

	client.KubeClient = fakeClient
	assert.Assert(t, !filterOn(t, s, other, moveNodeX), "the GPU the pod still holds must not be handed out again")
}

// duringScoring is a pod lister that runs run once, right after Filter looks
// up the trigger pod for the time after skip, under allocLock.
type duringScoring struct {
	listerscorev1.PodLister
	trigger string
	skip    int
	seen    int
	once    sync.Once
	run     func()
}

func (l *duringScoring) Pods(namespace string) listerscorev1.PodNamespaceLister {
	return duringScoringNamespace{PodNamespaceLister: l.PodLister.Pods(namespace), l: l}
}

type duringScoringNamespace struct {
	listerscorev1.PodNamespaceLister
	l *duringScoring
}

func (n duringScoringNamespace) Get(name string) (*corev1.Pod, error) {
	pod, err := n.PodNamespaceLister.Get(name)
	if name == n.l.trigger {
		if n.l.seen++; n.l.seen > n.l.skip {
			n.l.once.Do(n.l.run)
		}
	}
	return pod, err
}

// A pod deleted while Filter scores it finds no cached entry, so its delete
// removes nothing. If Filter's patch then fails, whatever the error, the
// reservation must not come back for a pod that is gone or was replaced.
func Test_Filter_PatchFailureDoesNotRestoreADeletedPod(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		reason  string
		replace bool
	}{
		{name: "deleted, not found", status: http.StatusNotFound, reason: "NotFound"},
		{name: "deleted, conflict", status: http.StatusConflict, reason: "Conflict"},
		{name: "deleted, timeout"},
		{name: "replaced under the same name", status: http.StatusConflict, reason: "Conflict", replace: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := asking("gone", 10, 8000)
			other := asking("other", 10, 1000)
			s := nominationScheduler(t, pod, other)
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			assert.NilError(t, indexer.Add(pod))
			assert.NilError(t, indexer.Add(other))
			s.podLister = listerscorev1.NewPodLister(indexer)
			assert.Assert(t, filterOn(t, s, pod, moveNodeX))

			trigger := asking("trigger", 10, 1)
			s.preemptionPlans = map[k8stypes.UID]*preemptionPlan{trigger.UID: {pod: trigger, at: time.Now()}}
			s.podLister = &duringScoring{PodLister: s.podLister, trigger: trigger.Name, run: func() {
				// The informer drops the pod, then runs its delete handler.
				assert.Check(t, indexer.Delete(pod))
				if tc.replace {
					replacement := pod.DeepCopy()
					replacement.UID = "new-uid"
					assert.Check(t, indexer.Add(replacement))
				}
				s.onDelPod(pod)
			}}

			previous := filterPatchTimeout
			filterPatchTimeout = 200 * time.Millisecond
			t.Cleanup(func() { filterPatchTimeout = previous })
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 0 {
					select {
					case <-release:
					case <-r.Context().Done():
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":%q,"code":%d}`, tc.reason, tc.status)
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			failing, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			assert.NilError(t, err)
			fakeClient := client.KubeClient
			client.KubeClient = failing
			_, err = s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{moveNodeX}})
			client.KubeClient = fakeClient
			assert.Assert(t, err != nil)

			_, cached := s.podManager.GetPod(pod)
			assert.Assert(t, !cached, "a deleted pod's reservation must not be restored")
			assert.Assert(t, filterOn(t, s, other, moveNodeX), "the deleted pod's GPU must be free again")
		})
	}
}

// A pod deleted just after the failed Filter found it in the informer must
// still lose its reservation. Its delete handler returns at once when it finds
// no cached entry, so the entry has to be back before that lookup.
func Test_Filter_DeleteDuringTheRestoreCheck(t *testing.T) {
	pod := asking("racing", 10, 8000)
	pod.ResourceVersion = "42"
	other := asking("other", 10, 1000)
	s := nominationScheduler(t, pod, other)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	assert.NilError(t, indexer.Add(pod))
	assert.NilError(t, indexer.Add(other))
	s.podLister = listerscorev1.NewPodLister(indexer)
	assert.Assert(t, filterOn(t, s, pod, moveNodeX))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Conflict","code":409}`))
	}))
	t.Cleanup(server.Close)
	conflicting, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	assert.NilError(t, err)

	deleted := make(chan struct{})
	// Filter looks the pod up when it starts, and again to check whether it is
	// gone after the failed patch.
	s.podLister = &duringScoring{PodLister: s.podLister, trigger: pod.Name, skip: 1, run: func() {
		assert.Check(t, indexer.Delete(pod))
		if _, tracked := s.podManager.GetPod(pod); !tracked {
			// Returns without allocLock, as it would in the informer.
			s.onDelPod(pod)
			close(deleted)
			return
		}
		go func() {
			defer close(deleted)
			s.onDelPod(pod)
		}()
	}}

	fakeClient := client.KubeClient
	client.KubeClient = conflicting
	_, err = s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{moveNodeX}})
	client.KubeClient = fakeClient
	assert.Assert(t, apierrors.IsConflict(err), "got %v", err)
	select {
	case <-deleted:
	case <-time.After(5 * time.Second):
		t.Fatal("the delete handler did not finish")
	}

	_, cached := s.podManager.GetPod(pod)
	assert.Assert(t, !cached)
	assert.Assert(t, filterOn(t, s, other, moveNodeX), "the deleted pod's GPU must be free again")
}

// A pod deleted after Filter restored its reservation finds the entry, so its
// delete removes it.
func Test_Filter_RestoredReservationIsRemovedByALaterDelete(t *testing.T) {
	pod := asking("later", 10, 8000)
	pod.ResourceVersion = "42"
	other := asking("other", 10, 1000)
	s := nominationScheduler(t, pod, other)
	assert.Assert(t, filterOn(t, s, pod, moveNodeX))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Conflict","code":409}`))
	}))
	t.Cleanup(server.Close)
	conflicting, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	assert.NilError(t, err)
	fakeClient := client.KubeClient
	client.KubeClient = conflicting
	_, err = s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{moveNodeX}})
	assert.Assert(t, apierrors.IsConflict(err), "got %v", err)
	client.KubeClient = fakeClient

	_, cached := s.podManager.GetPod(pod)
	assert.Assert(t, cached, "a live pod keeps its reservation")
	s.onDelPod(pod)
	_, cached = s.podManager.GetPod(pod)
	assert.Assert(t, !cached)
	assert.Assert(t, filterOn(t, s, other, moveNodeX))
}
