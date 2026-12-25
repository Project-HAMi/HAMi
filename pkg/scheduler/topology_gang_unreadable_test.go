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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

func TestGangClaimRestorationSkipsUnreadablePendingPod(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	badRequest := func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("1.5")
	}
	// a-1-bad sorts ahead of a-2 and a-3, so restoration must skip it and
	// still reconstruct gang A's domain claim from the readable pending pods.
	a0 := c.pod("a-0", "a", 3, 1, 100)
	_ = c.pod("a-1-bad", "a", 3, 1, 100, badRequest)
	a2 := c.pod("a-2", "a", 3, 1, 100)
	a3 := c.pod("a-3", "a", 3, 1, 100)
	b := c.gang("b", 2, 1, 100)

	c.place(a0)
	view := c.s.topology.Load()
	c.s.onStoppedLeading()
	c.s.topology.Store(view)
	c.s.synced.Store(true)

	c.s.allocLock.Lock()
	c.s.restoreTopologyGangClaims()
	c.s.allocLock.Unlock()

	require.True(t, c.s.topologyClaimsRestored.Load())
	require.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a0)), "restoration must skip the unreadable pod and reconstruct gang A's claim")

	node, msg := c.result(b[0])
	require.Empty(t, msg)
	require.Empty(t, node, "restored gang must protect its domain from competing gangs")
	require.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a0)))

	c.place(a2)
	c.place(a3)
}

func TestTopologyGangMembersSkipsUnreadableSibling(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	badRequest := func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("1.5")
	}
	task := c.pod("g-0", "g", 2, 1, 100)
	badSibling := c.pod("g-1-bad", "g", 2, 1, 100, badRequest)
	goodSibling := c.pod("g-2-good", "g", 2, 1, 100)

	reqs, err := device.Resourcereqs(task)
	require.NoError(t, err)

	members, err := c.s.topologyGangMembers(task, reqs, []*corev1.Pod{badSibling, goodSibling}, 2)
	require.NoError(t, err)
	require.Len(t, members, 2)
	require.Equal(t, goodSibling.Name, members[1].pod.Name)

	_, err = c.s.topologyGangMembers(task, reqs, []*corev1.Pod{badSibling}, 2)
	var waiting *topologyGangWaitingError
	require.True(t, errors.As(err, &waiting), "expected waiting error when only an unreadable sibling exists, got %v", err)
}
