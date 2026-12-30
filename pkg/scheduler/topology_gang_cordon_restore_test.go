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
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func setTopologyGangNodeCordon(c *gangCluster, name string, cordon bool) {
	c.t.Helper()
	old, err := c.s.nodeLister.Get(name)
	require.NoError(c.t, err)
	node := old.DeepCopy()
	var kept []corev1.Taint
	for _, tt := range node.Spec.Taints {
		if tt.Key != corev1.TaintNodeUnschedulable {
			kept = append(kept, tt)
		}
	}
	node.Spec.Taints = kept
	node.Spec.Unschedulable = cordon
	if cordon {
		node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{
			Key:    corev1.TaintNodeUnschedulable,
			Effect: corev1.TaintEffectNoSchedule,
		})
	}
	require.NoError(c.t, c.nodeIndexer.Update(node))
	// Refresh nodeManager's cached Node as device registration does in production.
	if info, ok := c.s.GetNodes([]string{name})[name]; ok && info != nil {
		info.Node = node.DeepCopy()
		c.s.addNode(name, info)
	}
}

// TestGangClaimSurvivesRestartAcrossNodeCordon verifies that a half-placed gang
// keeps its Domain Lease after a restart while a sibling node is cordoned. Its
// unschedulable taint keeps the restore gang-fit check from counting node1's free
// card, so restore alone claims nothing on master; an ordinary pod (whose candidate
// nodes kube-scheduler has already stripped of cordoned nodes) can then steal
// node0's last free card and strand the gang even after node1 is uncordoned.
func TestGangClaimSurvivesRestartAcrossNodeCordon(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2) // node0,node1 share tier-1 rack HyperNode0; 2 GPUs each
	a := c.gang("a", 3, 1, 100)
	c.place(a[0], "node0")

	// Leave one free GPU on node0 and one free GPU on node1, then cordon node1.
	c.occupy(c.pod("keep-n1", "", 0, 0, 100), "node1")
	setTopologyGangNodeCordon(c, "node1", true)

	view := c.s.topology.Load()
	c.s.onStoppedLeading()
	c.s.topology.Store(view)
	c.s.synced.Store(true)

	group := topologyGroupKey(a[0])
	c.s.allocLock.Lock()
	c.s.restoreTopologyGangClaims()
	c.s.allocLock.Unlock()
	require.True(t, c.s.topologyDomainLease.Owns(group),
		"restoration must hold the bound member's domain even while cordon taints block the gang fit check")

	// kube-scheduler's NodeUnschedulable/NodeTaints plugins only send node0 as candidate while node1 is cordoned.
	plain := c.pod("plain", "", 0, 0, 100)
	assert.Empty(t, c.filter(plain, "node0"), "ordinary pod must not steal node0's free card from the bound gang")

	setTopologyGangNodeCordon(c, "node1", false)
	c.place(a[1])
	c.place(a[2])
	assert.False(t, c.s.topologyDomainLease.Owns(group), "completed gang must release its Domain Lease")
}
