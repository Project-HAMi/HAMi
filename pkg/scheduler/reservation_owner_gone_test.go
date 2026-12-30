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
	"errors"
	"testing"

	"gotest.tools/v3/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// An owner deleted while no scheduler ran leaves no delete event behind, for
// example during an upgrade or after a crash. The reservation must still be
// released, not hold its GPU until the TTL.
func Test_syncReservations_ReleasesWhenTheOwnerWasDeletedWhileDown(t *testing.T) {
	other := asking("other", 0, 4000)
	s := nominationScheduler(t, other)
	sync := withReservations(t, s, reserving("r", "owner", 6000))
	// The owner goes away, and the scheduler sees no delete event for it.
	assert.NilError(t, s.kubeClient.CoreV1().Pods("default").Delete(context.Background(), "reservation-owner-owner", metav1.DeleteOptions{}))

	phase, message := sync("r")
	assert.Equal(t, phase, reservationReleased, message)
	assert.Equal(t, message, "pod owner was deleted")
	assert.Assert(t, filterOn(t, s, other, moveNodeX), "the GPU is free again")
}

// The pod cache can lag behind the reservation informer for an owner created
// moments ago. An owner the API server still has keeps its reservation.
func Test_syncReservations_KeepsAnOwnerTheCacheHasNotSeen(t *testing.T) {
	other := asking("other", 0, 4000)
	s := nominationScheduler(t, other)
	_, err := s.kubeClient.CoreV1().Pods("default").Create(context.Background(), asking("owner", 0, 6000), metav1.CreateOptions{})
	assert.NilError(t, err)
	sync := withReservations(t, s, reserving("r", "owner", 6000))

	phase, message := sync("r")
	assert.Equal(t, phase, reservationHeld, message)
	assert.Assert(t, !filterOn(t, s, other, moveNodeX), "the reservation holds 6000 MiB")
}

// A failed read of the API server says nothing about the owner. The
// reservation stays, and the next run asks again.
func Test_syncReservations_KeepsTheReservationWhenTheLookupFails(t *testing.T) {
	s := nominationScheduler(t)
	sync := withReservations(t, s, reserving("r", "owner", 6000))
	assert.NilError(t, s.kubeClient.CoreV1().Pods("default").Delete(context.Background(), "reservation-owner-owner", metav1.DeleteOptions{}))
	clientset, ok := s.kubeClient.(*fake.Clientset)
	assert.Assert(t, ok)
	failing := true
	clientset.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, errors.New("the API server is not reachable")
		}
		return false, nil, nil
	})

	phase, message := sync("r")
	assert.Equal(t, phase, reservationHeld, message)

	failing = false
	phase, message = sync("r")
	assert.Equal(t, phase, reservationReleased, message)
	assert.Equal(t, message, "pod owner was deleted")
}
