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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gotest.tools/v3/assert"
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
		assert.Assert(t, err != nil, "a patch that times out must fail the filter")
	case <-time.After(5 * time.Second):
		t.Fatal("Filter is still blocked on the annotation patch")
	}

	assert.Assert(t, s.allocLock.TryLock(), "allocLock is still held after the patch failed")
	s.allocLock.Unlock()

	_, cached := s.podManager.GetPod(pod)
	assert.Assert(t, !cached, "a failed patch must not leave the reservation cached")
}
