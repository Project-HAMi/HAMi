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
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/HAMi/pkg/util"
)

func simulateSchedulerRestart(c *gangCluster) {
	c.t.Helper()
	view := c.s.topology.Load()
	c.s.onStoppedLeading()
	c.s.topology.Store(view)
	c.s.synced.Store(true)
}

// TestGangClaimRestoreUnlimitedTierLastMemberDoesNotClaimCluster verifies that
// restoreTopologyGangClaims mirrors applyTopologyGangFilter and does not claim
// the cluster-wide MaxTier domain when only one member remains under an
// unlimited tier cap (both when the remaining member is gated and when it is
// pending).
func TestGangClaimRestoreUnlimitedTierLastMemberDoesNotClaimCluster(t *testing.T) {
	unlimited := func(p *corev1.Pod) {
		delete(p.Annotations, util.TopologyHighestTierAnnotationKey)
	}
	for _, gated := range []bool{true, false} {
		name := "ungated_sibling_pending_non_nil"
		if gated {
			name = "gated_sibling_pending_nil"
		}
		t.Run(name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:2], 2)
			a0 := c.pod("a-0", "a", 2, 0, 100, unlimited)
			a1 := c.pod("a-1", "a", 2, 0, 100, unlimited)
			c.place(a0)
			if gated {
				c.sync(a1.Name, func(p *corev1.Pod) {
					p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "wait"}}
				})
			}

			simulateSchedulerRestart(c)
			c.s.allocLock.Lock()
			c.s.restoreTopologyGangClaims()
			c.s.allocLock.Unlock()

			assert.False(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a0)),
				"last remaining member with unlimited tier must not claim cluster-wide MaxTier domain")
		})
	}
}
