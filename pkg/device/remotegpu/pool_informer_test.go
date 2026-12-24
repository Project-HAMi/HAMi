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

package remotegpu

import (
	"context"
	"errors"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

const (
	cachedCard     = "gpu-a/GPU-1"
	cachedEndpoint = "10.0.0.5:14834"
)

func alwaysSynced() bool { return true }

// failingPodLister fails every List. No other method may be called.
type failingPodLister struct{ listerscorev1.PodLister }

func (failingPodLister) List(labels.Selector) ([]*corev1.Pod, error) {
	return nil, errors.New("cache unavailable")
}

// apiServer stands in for the Pod list the pool confirms expiry against.
type apiServer struct {
	pods  []corev1.Pod
	err   error
	lists int
	// during runs while a list is in flight.
	during func()
}

func (a *apiServer) list(context.Context) ([]corev1.Pod, error) {
	a.lists++
	if a.during != nil {
		a.during()
	}
	return a.pods, a.err
}

// informerPool is a pool reading pods from the returned informer store, with
// one server holding one card.
func informerPool(t *testing.T) (*pool, cache.Indexer, *apiServer) {
	t.Helper()
	stubFleet(t, []corev1.Node{lupineNode("gpu-a", "10.0.0.5", "", []*device.DeviceInfo{gpu("GPU-1", 40000)})}, nil, nil)
	api := &apiServer{}
	listPods = api.list
	store := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	p := newPool(DefaultLupinePort)
	p.setPodLister(listerscorev1.NewPodLister(store), alwaysSynced)
	refreshPool(p)
	return p, store, api
}

func refreshPool(p *pool) {
	p.mu.Lock()
	p.forcedAt = time.Time{}
	p.mu.Unlock()
	p.refreshNow(context.Background())
}

// ageBookings makes every booking older than heldTTL.
func ageBookings(p *pool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	old := time.Now().Add(-heldTTL - time.Second)
	for _, pods := range p.held {
		for pod, b := range pods {
			b.at = old
			pods[pod] = b
		}
	}
	for pod, h := range p.heldEndpoints {
		h.at = old
		p.heldEndpoints[pod] = h
	}
}

// cachedPod is a pod as the informer holds it after Filter wrote its
// allocation of the whole card, placed on node unless that is empty.
func cachedPod(uid, node string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: uid, Namespace: "work", UID: types.UID(uid), Annotations: map[string]string{
			AllocatedAnnos: device.EncodePodSingleDevice(device.PodSingleDevice{{
				{UUID: cachedCard, Type: RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100},
			}}),
			LupineServerAnno: cachedEndpoint,
		}},
		Spec:   corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// bookPod books the card and an endpoint for a pod, as Filter does.
func bookPod(t *testing.T, p *pool, uid string) {
	t.Helper()
	p.hold(types.UID(uid), cachedCard)
	ep, ok := p.assignEndpoint("gpu-a", uid)
	assert.Assert(t, ok)
	assert.Equal(t, ep, cachedEndpoint)
}

func endpointHeld(p *pool, uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.heldEndpoints[uid]
	return ok
}

func endpointFree(p *pool, ep string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, h := range p.heldEndpoints {
		if h.endpoint == ep {
			return false
		}
	}
	return !p.taken[ep]
}

func TestInformerPool_CountsOnlyPlacedRunningPods(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pod      *corev1.Pod
		reserved bool
	}{
		{"running", cachedPod("p", "cpu-1", corev1.PodRunning), true},
		{"placed, not started", cachedPod("p", "cpu-1", corev1.PodPending), true},
		{"not placed", cachedPod("p", "", corev1.PodPending), false},
		{"succeeded", cachedPod("p", "cpu-1", corev1.PodSucceeded), false},
		{"failed", cachedPod("p", "cpu-1", corev1.PodFailed), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, store, api := informerPool(t)
			assert.NilError(t, store.Add(tc.pod))
			refreshPool(p)
			assert.Equal(t, p.reserved(cachedCard), tc.reserved)
			assert.Equal(t, endpointFree(p, cachedEndpoint), !tc.reserved)

			assert.NilError(t, store.Delete(tc.pod))
			refreshPool(p)
			assert.Assert(t, !p.reserved(cachedCard), "a pod gone from the cache holds nothing")
			assert.Assert(t, endpointFree(p, cachedEndpoint))
			assert.Equal(t, api.lists, 0, "nothing was booked, so nothing to confirm")
		})
	}
}

// A cache that cannot be read is a failed list, not an empty cluster: it frees
// no reservation and expires no booking, with or without servers.
func TestInformerPool_UnreadableCacheFreesNothing(t *testing.T) {
	empty := listerscorev1.NewPodLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	for _, tc := range []struct {
		name   string
		lister listerscorev1.PodLister
		synced cache.InformerSynced
	}{
		{"unsynced", empty, func() bool { return false }},
		{"list error", failingPodLister{}, alwaysSynced},
	} {
		for _, servers := range []bool{true, false} {
			name := tc.name + ", servers listed"
			if !servers {
				name = tc.name + ", no servers"
			}
			t.Run(name, func(t *testing.T) {
				p, store, api := informerPool(t)
				bookPod(t, p, "waiting")
				live := cachedPod("live", "cpu-1", corev1.PodRunning)
				live.Annotations[LupineServerAnno] = "10.0.0.5:14835"
				assert.NilError(t, store.Add(live))
				refreshPool(p)
				ageBookings(p)

				if !servers {
					listLupineNodes = func(context.Context) ([]corev1.Node, error) { return nil, nil }
				}
				p.setPodLister(tc.lister, tc.synced)
				refreshPool(p)
				assert.Equal(t, p.usage(cachedCard, "").users, 2, "the live pod and the booking both count")
				assert.Assert(t, !endpointFree(p, "10.0.0.5:14835"), "the live pod's endpoint")
				assert.Assert(t, endpointHeld(p, "waiting"))
				assert.Equal(t, api.lists, 0, "nothing expires against an unreadable cache")
			})
		}
	}
}

// expire ages every booking past heldTTL and refreshes.
func expire(p *pool) {
	ageBookings(p)
	refreshPool(p)
}

// Filter booked the pod but nothing bound it. The booking has to run out while
// the pod is still pending, and Bind must then refuse it.
func TestInformerPool_PendingPodBookingExpires(t *testing.T) {
	p, store, api := informerPool(t)
	bookPod(t, p, "p")
	pending := cachedPod("p", "", corev1.PodPending)
	assert.NilError(t, store.Add(pending))
	api.pods = []corev1.Pod{*pending}
	refreshPool(p)
	assert.Assert(t, p.reserved(cachedCard), "a recent booking stays")
	assert.Equal(t, api.lists, 0, "no list until a booking is due")

	expire(p)
	assert.Equal(t, api.lists, 1)
	assert.Assert(t, !p.reserved(cachedCard))
	assert.Assert(t, endpointFree(p, cachedEndpoint))
	assert.Assert(t, !p.pin("p"), "Bind must fit the pod again")
}

// The watch stalls while the pod is bound, so the cache goes on showing it
// unplaced, or not at all. The API server says where it is: its card and
// endpoint stay held for as long as it is there.
func TestInformerPool_StalledCacheDoesNotExpireABoundPod(t *testing.T) {
	for _, cached := range []bool{true, false} {
		// "gone" is also the pod that was created, bound and deleted within
		// one gap in the watch, so that no event of it ever arrives.
		for _, next := range []string{"gone", "finished", "replaced", "shown by the cache"} {
			name := "cached unplaced, then " + next
			if !cached {
				name = "not cached, then " + next
			}
			t.Run(name, func(t *testing.T) {
				p, store, api := informerPool(t)
				if cached {
					assert.NilError(t, store.Add(cachedPod("p", "", corev1.PodPending)))
				}
				bookPod(t, p, "p")
				api.pods = []corev1.Pod{*cachedPod("p", "cpu-1", corev1.PodRunning)}
				for i := range 2 {
					expire(p)
					assert.Assert(t, p.reserved(cachedCard), "the card of a bound pod")
					assert.Assert(t, !endpointFree(p, cachedEndpoint), "the endpoint of a bound pod")
					assert.Equal(t, api.lists, i+1)
				}
				refreshPool(p)
				assert.Equal(t, api.lists, 2, "a confirmed booking is not due again for heldTTL")

				switch next {
				case "gone":
					api.pods = nil
				case "finished":
					api.pods = []corev1.Pod{*cachedPod("p", "cpu-1", corev1.PodSucceeded)}
				case "replaced":
					other := cachedPod("new", "cpu-1", corev1.PodRunning)
					other.Name = "p"
					api.pods = []corev1.Pod{*other}
				case "shown by the cache":
					assert.NilError(t, store.Add(cachedPod("p", "cpu-1", corev1.PodRunning)))
					refreshPool(p)
					assert.Equal(t, len(p.held), 0, "the cache caught up, so the booking is dropped")
					assert.Assert(t, !endpointHeld(p, "p"))
					assert.Assert(t, p.reserved(cachedCard), "now held through the pod itself")
					return
				}
				expire(p)
				assert.Assert(t, !p.reserved(cachedCard))
				assert.Assert(t, endpointFree(p, cachedEndpoint))
			})
		}
	}
}

func TestInformerPool_FailedListKeepsExpiredBookings(t *testing.T) {
	p, _, api := informerPool(t)
	bookPod(t, p, "p")
	api.err = errors.New("apiserver unavailable")
	expire(p)
	assert.Assert(t, p.reserved(cachedCard))
	assert.Assert(t, endpointHeld(p, "p"))

	api.err = nil
	refreshPool(p)
	assert.Assert(t, !p.reserved(cachedCard), "released once a list succeeds")
	assert.Assert(t, !endpointHeld(p, "p"))
}

// The list runs without the lock, so Filter or Bind can act on the pod while it
// is in flight. Its answer is then out of date and must not be applied.
func TestInformerPool_ChangeDuringConfirmationWins(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, p *pool)
	}{
		{"booked again", func(t *testing.T, p *pool) { bookPod(t, p, "p") }},
		{"Bind started", func(t *testing.T, p *pool) { assert.Assert(t, p.pin("p")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, api := informerPool(t)
			bookPod(t, p, "p")
			api.during = func() { tc.change(t, p) }
			expire(p)
			assert.Equal(t, api.lists, 1)
			assert.Assert(t, p.reserved(cachedCard))
			assert.Assert(t, endpointHeld(p, "p"))
		})
	}
}
