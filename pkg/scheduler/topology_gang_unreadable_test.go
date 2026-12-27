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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Project-HAMi/HAMi/pkg/util"
)

func unreadableRequest(p *corev1.Pod) {
	p.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("1.5")
}

func badWeights(p *corev1.Pod) {
	p.Annotations[util.DeviceScoringWeightsAnnotationKey] = "slot=1,core=-1,memory=3"
}

// A half placed gang keeps its rack over a restart even when a pending member
// cannot be read, and completes once that member is repaired.
func TestGangClaimSurvivesRestartWithUnreadableMember(t *testing.T) {
	for _, tt := range []struct {
		name string
		size int
		bad  int
		make func(*corev1.Pod)
	}{
		{"first pending member", 3, 1, unreadableRequest},
		{"last pending member", 3, 2, unreadableRequest},
		{"only pending member", 2, 1, unreadableRequest},
		{"unreadable weights", 3, 1, badWeights},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:2], 2)
			a, b := c.gang("a", tt.size, 1, 100), c.gang("b", 5-tt.size, 1, 100)
			c.place(a[0])
			bad := a[tt.bad].DeepCopy()
			tt.make(bad)
			require.NoError(t, c.pods.Update(bad))
			view := c.s.topology.Load()
			c.s.onStoppedLeading()
			c.s.topology.Store(view)
			c.s.synced.Store(true)

			assert.Empty(t, c.filter(b[0]))
			require.NoError(t, c.pods.Update(a[tt.bad]))
			for _, pod := range a[1:] {
				c.place(pod)
			}
		})
	}
}

// An ordinary Pod does not get the last card of a half placed gang while the
// waiting member cannot be read, but it does once the claim expires.
func TestGangHoldCoversUnreadableMember(t *testing.T) {
	for name, bad := range map[string][]int{"waiting member": {1}, "every member": {0, 1}} {
		t.Run(name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:2], 2)
			a := c.gang("a", 2, 1, 100)
			c.place(a[0])
			c.place(c.pod("plain-0", "", 0, 0, 100))
			c.place(c.pod("plain-1", "", 0, 0, 100))
			for _, i := range bad {
				pod := a[i].DeepCopy()
				unreadableRequest(pod)
				require.NoError(t, c.pods.Update(pod))
			}
			plain := c.pod("plain-2", "", 0, 0, 100)
			assert.Empty(t, c.filter(plain))
			c.s.topologyDomainLease.now = func() time.Time { return time.Now().Add(2 * defaultTopologyDomainLeaseTTL) }
			assert.NotEmpty(t, c.filter(plain))
		})
	}
}

// An unreadable worker is counted like the readable worker, not like the placed
// leader that asks for two cards. A worker without cards does not stand in.
func TestGangHoldCountsUnreadableWorkerAsWorker(t *testing.T) {
	for name, tt := range map[string]struct {
		worker string
		want   int
	}{"worker with a card": {"1", 2}, "worker without cards": {"0", 2}} {
		for bad := 1; bad <= 2; bad++ {
			t.Run(fmt.Sprint(name, ", unreadable ", bad), func(t *testing.T) {
				c := newGangCluster(t, cceTopologyNodes()[:2], 3)
				gpus := func(n string) func(*corev1.Pod) {
					return func(p *corev1.Pod) { p.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse(n) }
				}
				leader := c.pod("a-0", "a", 3, 1, 100, gpus("2"))
				workers := []*corev1.Pod{c.pod("a-1", "a", 3, 1, 100), c.pod("a-2", "a", 3, 1, 100)}
				c.place(leader)
				for i, pod := range workers {
					pod = pod.DeepCopy()
					if gpus(tt.worker)(pod); i+1 == bad {
						unreadableRequest(pod)
						require.False(t, topologyGangRequestReadable(pod))
					}
					require.NoError(t, c.pods.Update(pod))
				}
				demand, known := c.s.topologyClaimLiveDeviceDemand(topologyGroupKey(leader))
				assert.True(t, known)
				assert.Equal(t, tt.want, demand)
			})
		}
	}
}

// The placed leader asks for two devices and each worker for one, so only a
// worker can stand in for the unreadable worker.
func TestGangClaimRestoreUsesPendingMemberRequest(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	leader := c.pod("a-0", "a", 3, 1, 100, func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("2")
	})
	bad := c.pod("a-1", "a", 3, 1, 100)
	c.pod("a-2", "a", 3, 1, 100)
	rival := c.gang("b", 2, 1, 100)
	c.place(leader)
	unreadableRequest(bad)
	require.NoError(t, c.pods.Update(bad))
	view := c.s.topology.Load()
	c.s.onStoppedLeading()
	c.s.topology.Store(view)
	c.s.synced.Store(true)
	assert.Empty(t, c.filter(rival[0]))
	assert.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(leader)))
}

// The first rack has two devices and four CPUs per node left for the gang. A
// member that needs more keeps that need when another part of it is unreadable.
func TestGangClaimRestoreKeepsReadablePartOfMember(t *testing.T) {
	needs := func(name corev1.ResourceName, value string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			res := &p.Spec.Containers[0].Resources
			if res.Requests == nil {
				res.Requests = corev1.ResourceList{}
			}
			res.Limits[name], res.Requests[name] = resource.MustParse(value), resource.MustParse(value)
		}
	}
	for _, tt := range []struct {
		name string
		need func(*corev1.Pod)
		bad  func(*corev1.Pod)
	}{
		{"devices with broken weights", needs("hami.io/gpu", "2"), badWeights},
		{"CPU with an unreadable device request", needs(corev1.ResourceCPU, "8"), unreadableRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			restored := func(mutate func(*corev1.Pod)) []string {
				nodes := cceTopologyNodes()[:4]
				for i, cpu := range []string{"4", "4", "16", "16"} {
					nodes[i].Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}
				}
				c := newGangCluster(t, nodes, 2)
				placed := c.pod("a-0", "a", 3, 2, 100)
				big := c.pod("a-1", "a", 3, 2, 100, tt.need)
				c.pod("a-2", "a", 3, 2, 100, func(p *corev1.Pod) {
					p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "log"})
				})
				// Place the ordinary Pod first. After the gang member binds, the hold
				// keeps the remaining rack capacity for the unfinished gang.
				c.place(c.pod("other", "", 0, 0, 100), "node1")
				c.place(placed, "node0")
				mutate(big)
				require.NoError(t, c.pods.Update(big))
				view := c.s.topology.Load()
				c.s.onStoppedLeading()
				c.s.topology.Store(view)
				c.s.allocLock.Lock()
				defer c.s.allocLock.Unlock()
				c.s.restoreTopologyGangClaims()
				return c.s.topologyDomainLease.OwnedDomains(topologyGroupKey(placed))
			}
			want := restored(func(*corev1.Pod) {})
			require.NotEmpty(t, want)
			assert.Equal(t, want, restored(tt.bad))
		})
	}
}

// A claim restored for a member that was not bound yet goes away with its
// failed Bind, unless another member is bound.
func TestRestoredGangClaimAfterFailedBind(t *testing.T) {
	for _, tt := range []struct {
		name    string
		sibling func(*corev1.Pod)
		bound   bool
	}{
		{"readable sibling", func(*corev1.Pod) {}, false},
		{"unreadable sibling", unreadableRequest, false},
		{"bound member", unreadableRequest, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:2], 2)
			a, b := c.gang("a", 4, 1, 100), c.gang("b", 2, 1, 100)
			if tt.bound {
				c.place(a[3])
			}
			node := c.filter(a[0])
			require.NotEmpty(t, node)
			sibling := a[1].DeepCopy()
			tt.sibling(sibling)
			require.NoError(t, c.pods.Update(sibling))
			view := c.s.topology.Load()
			c.s.onStoppedLeading()
			c.s.topology.Store(view)
			c.s.synced.Store(true)
			assert.Empty(t, c.filter(b[0]))
			c.api.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return action.GetSubresource() == "binding", nil, errors.New("bind refused")
			})
			require.Contains(t, c.bind(a[0], node), "bind refused")
			assert.Equal(t, tt.bound, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])))
		})
	}
}

// A task admitted for two pods gives a slot back when its Job shrinks to one,
// even when the pod's request can no longer be read.
func TestSuperpodScaleDownWithUnreadablePod(t *testing.T) {
	holder := review3830Pod("holder", "team-a", "job", "2", "superpod")
	holder.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: "train"}}
	s := review3830Scheduler(t, holder)
	live := review3830Admit(t, s, holder)
	bad := live.DeepCopy()
	unreadableRequest(bad)
	s.podLister = newTestPodLister(t, bad)
	s.onUpdatePod(live, bad)
	for _, tt := range []struct {
		parallelism int32
		want        int64
	}{{2, 1}, {1, 0}} {
		s.replicaSetLister, s.statefulSetLister, s.jobLister = newSuperpodTestListers(t, &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "train", Namespace: "team-a"},
			Spec:       batchv1.JobSpec{Parallelism: &tt.parallelism},
		})
		got, _ := review3830Reservations(t, s)
		assert.Equal(t, tt.want, got, "parallelism %d", tt.parallelism)
	}
}
