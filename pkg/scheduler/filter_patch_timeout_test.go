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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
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
